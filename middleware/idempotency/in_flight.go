package idempotency

import (
	"sync"
	"time"
)

// flightEntry records the fingerprint of the request that currently holds a key.
type flightEntry struct {
	// fingerprint is empty when the request holding the key runs without a
	// RequestFingerprint; such a key keeps the key-alone behavior and never
	// reports a conflict.
	fingerprint string
}

// failure is the tombstone left under a key whose response could not be stored.
// A request that meets it fails instead of running the handler again, as the
// outcome of the write that failed to record cannot be told apart from one
// that never happened. It outlives the lock and expires after ttl.
type failure struct {
	err       error
	expiresAt time.Time
}

// inFlight tracks the keys a request is currently handling inside this process.
// The storage entry exists only once the handler has produced and stored its
// response, so without this registry a concurrent request could not tell a
// different payload in flight apart from the first attempt: it would wait and
// then replay a response its own request never caused. The registry is
// consulted under the key lock, so each map has at most one writer at a time;
// the mutex only guards the map against the lock-free reads of other keys.
type inFlight struct {
	entries  map[string]*flightEntry
	failures map[string]failure
	mu       sync.Mutex
}

// begin records that the caller, having acquired the key lock, is handling a
// request for key. An entry already there means another pass took over the
// same lock, in which case the original entry and its fingerprint are kept.
func (f *inFlight) begin(key, fingerprint string) *flightEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.entries == nil {
		f.entries = make(map[string]*flightEntry)
	}
	if entry, ok := f.entries[key]; ok {
		return entry
	}
	entry := &flightEntry{fingerprint: fingerprint}
	f.entries[key] = entry
	return entry
}

// end removes the entry for key when it is the one begin returned. An entry a
// later pass registered, or one already gone, leaves the map untouched.
func (f *inFlight) end(key string, entry *flightEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if current, ok := f.entries[key]; ok && current == entry {
		delete(f.entries, key)
	}
}

// lookup returns the entry recorded for key, if a request is currently handling
// it. It never blocks: callers probe while another goroutine holds the key
// lock, and only need the fingerprint to decide between waiting and conflict.
func (f *inFlight) lookup(key string) (*flightEntry, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	entry, ok := f.entries[key]
	return entry, ok
}

// fail records that storing the response for key failed with err, so further
// requests for the key fail instead of running the handler again. The
// tombstone lasts ttl, matching how long a recorded response would have.
func (f *inFlight) fail(key string, err error, ttl time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures == nil {
		f.failures = make(map[string]failure)
	}
	f.failures[key] = failure{err: err, expiresAt: time.Now().Add(ttl)}
}

// failed reports the recorded storage failure for key, dropping an expired one.
func (f *inFlight) failed(key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tomb, ok := f.failures[key]
	if !ok {
		return false, nil
	}
	if time.Now().After(tomb.expiresAt) {
		delete(f.failures, key)
		return false, nil
	}
	return true, tomb.err
}
