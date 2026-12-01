package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/gofiber/fiber/v3/internal/redact"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/ctxlocal"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/fiber/v3/internal/unsent"
	"github.com/gofiber/fiber/v3/log"
)

// Inspired by https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-idempotency-key-header-02
// and https://github.com/penguin-statistics/backend-next/blob/f2f7d5ba54fc8a58f168d153baa17b2ad4a14e45/internal/pkg/middlewares/idempotency.go

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

const (
	localsKeyIsFromCache contextKey = iota //
	localsKeyWasPutToCache
	localsKeyHeld
)

// heldKeys is the keys a request holds the lock of, in any instance: one that reaches the middleware again with
// such a key, by RestartRouting or a second registration, would otherwise wait on its own lock.
type heldKeys struct{ keys []string }

var heldKeysPool = sync.Pool{New: func() any { return new(heldKeys) }}

// maxStoredStream is the longest stream of known length read into memory to store it.
const maxStoredStream = 1 << 20

// storagePrefix keeps responses apart from other middleware sharing the Storage,
// as the client chooses the key.
const storagePrefix = "idempotency:"

// isCookieHeader reports whether name is a header that sets a cookie: Set-Cookie
// or its obsolete RFC 2965 spelling.
func isCookieHeader(name string) bool {
	return utils.EqualFold(name, fiber.HeaderSetCookie) || utils.EqualFold(name, fiber.HeaderSetCookie2)
}

// scopedKey returns the key a response is stored under when Config.KeyScope is
// set: storagePrefix and a digest of the scope and the key together, the digest
// alone being the key it is locked under. The length of the scope goes in front
// of it, so no two pairs share the bytes that are hashed and a key cannot spell
// out another scope, and the digest has the same length whatever either is,
// which a storage that limits the length of its keys needs.
func scopedKey(scope, key string) string {
	// A user ID and a UUID fit the array; a longer pair grows onto the heap.
	var buf [128]byte
	b := utils.AppendUint(buf[:0], uint64(len(scope)))
	b = append(b, ':')
	b = append(b, scope...)
	b = append(b, key...)
	sum := sha256.Sum256(b)
	var out [len(storagePrefix) + sha256.Size*2]byte
	copy(out[:], storagePrefix)
	hex.Encode(out[len(storagePrefix):], sum[:])
	return string(out[:])
}

// IsFromCache reports whether the middleware served the response from the
// cache for the current request.
func IsFromCache(c fiber.Ctx) bool {
	return c.Locals(localsKeyIsFromCache) != nil
}

// WasPutToCache reports whether the middleware stored the response produced by
// the current request in the cache.
func WasPutToCache(c fiber.Ctx) bool {
	val := c.Locals(localsKeyWasPutToCache)
	if wasPut, ok := val.(bool); ok {
		return wasPut
	}
	return val != nil
}

// New creates idempotency middleware that caches responses keyed by the
// configured idempotency header.
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	maskKey := redact.Masker(!cfg.DisableValueRedaction)

	// Snapshot the configured names so later mutation of the caller's slice
	// cannot change an already-constructed handler. Matching uses
	// utils.EqualFold, so no lowercased copies are needed and comparing
	// against the canonical-case names fasthttp reports stays allocation-free.
	keepResponseHeaders := slices.Clone(cfg.KeepResponseHeaders)

	// inFlight holds the fingerprints of the requests this process is still
	// handling, so a concurrent one with another payload can be refused before
	// the response it would replay exists.
	flights := &inFlight{}

	// keepHeader reports whether a header the handler wrote is stored and a
	// stored one is replayed: with no list, every header but the cookies, which
	// only a name in the list keeps; with one, the named headers alone.
	keepHeader := func(header string) bool {
		if keepResponseHeaders == nil {
			return !isCookieHeader(header)
		}
		return slices.ContainsFunc(keepResponseHeaders, func(keep string) bool {
			return utils.EqualFold(header, keep)
		})
	}

	// maybeWriteCachedResponse replays the response stored under key when one
	// exists. It reports handled=true after answering the request. A stored
	// entry whose fingerprint differs from the request's own, both non-empty,
	// answers nothing and returns ErrFingerprintMismatch: the key belongs to
	// another request.
	maybeWriteCachedResponse := func(c fiber.Ctx, key, fingerprint string) (bool, error) {
		if val, err := cfg.Storage.GetWithContext(context.WithoutCancel(c.Context()), key); err != nil {
			return false, fmt.Errorf("failed to read response: %w", err)
		} else if val != nil {
			var res response
			if _, err := res.UnmarshalMsg(val); err != nil {
				return false, fmt.Errorf("failed to unmarshal response: %w", err)
			}

			// Both non-empty and unequal: the key was first used by a different
			// request. An entry or request without a fingerprint keeps the
			// key-alone behavior of an instance configured without one.
			if fingerprint != "" && res.Fingerprint != "" && fingerprint != res.Fingerprint {
				return false, ErrFingerprintMismatch
			}

			_ = c.Status(res.StatusCode)

			for header, vals := range res.Headers {
				// A stored entry goes through the same filter: one an earlier
				// version wrote, or one written under another configuration,
				// may hold more than this one keeps.
				if !keepHeader(header) {
					continue
				}
				for _, val := range vals {
					c.RequestCtx().Response.Header.Add(header, val)
				}
			}

			if len(res.Body) != 0 {
				if err := c.Send(res.Body); err != nil {
					return true, err
				}
			}

			_ = ctxlocal.Set(c, localsKeyIsFromCache, true)

			return true, nil
		}

		return false, nil
	}

	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Don't execute middleware if the idempotency key is empty
		key := c.Get(cfg.KeyHeader)
		if key == "" {
			return c.Next()
		}
		// A refused request runs no handler, so there is nothing to store for its retry.
		if errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}
		// Copied once, before anything reads it: the validator may keep what it
		// is handed, a handler that rewrote the header would not change what is
		// hashed or logged, and the lock and the storage retain the unscoped key.
		entryKey := storagePrefix + key
		key = entryKey[len(storagePrefix):]

		// Validate key
		if err := cfg.KeyHeaderValidate(key); err != nil {
			return err
		}

		// The key a response is stored and locked under: a digest of the scope
		// and the key when the config scopes it, otherwise the key alone.
		storageKey := key
		if cfg.KeyScope != nil {
			entryKey = scopedKey(cfg.KeyScope(c), key)
			storageKey = entryKey[len(storagePrefix):]
		}

		// Computed once, before the handler can consume or rewrite the body: the
		// fingerprint is what a later request has to match. An empty result
		// opts this request out of fingerprint conflict detection.
		fingerprint := ""
		if cfg.RequestFingerprint != nil {
			fingerprint = cfg.RequestFingerprint(c)
		}

		// The pass that holds the lock stores the response. The keys are internal state, kept on the RequestCtx past Locals.
		held, holding := c.RequestCtx().UserValue(localsKeyHeld).(*heldKeys)
		if holding && slices.Contains(held.keys, storageKey) {
			return c.Next()
		}

		// First-pass: if the idempotency key is in the storage, get and return the response
		if ok, err := maybeWriteCachedResponse(c, entryKey, fingerprint); err != nil {
			if errors.Is(err, ErrFingerprintMismatch) {
				return err
			}
			return fmt.Errorf("failed to write cached response at fastpath: %w", err)
		} else if ok {
			return nil
		}

		// A key whose response could not be stored refuses further requests
		// instead of letting them run the write again; the tombstone outlives
		// the lock of the request that failed.
		if failed, err := flights.failed(storageKey); failed {
			return fmt.Errorf("an earlier request failed to save its response: %w", err)
		}

		// A fingerprinted request first probes the lock: one another request
		// holds means a write is in flight, and only an identical retry may wait
		// for its response. Without a fingerprint, every request keeps the
		// wait-and-replay behavior and goes straight to the blocking Lock.
		tryLock, canTry := cfg.Lock.(TryLocker)
		lockedByProbe := false
		if fingerprint != "" && canTry {
			acquired, err := tryLock.TryLock(storageKey)
			if err != nil {
				return fmt.Errorf("failed to lock: %w", err)
			}
			if acquired {
				lockedByProbe = true
			} else if entry, ok := flights.lookup(storageKey); ok && entry.fingerprint != "" && entry.fingerprint != fingerprint {
				// The holder is still running, so the storage cannot answer
				// yet: a different request under the same key is refused
				// before its handler can run a second business write.
				return ErrRequestInFlight
			}
		}
		if !lockedByProbe {
			// Either a probe that lost to an identical request, which waits for
			// the holder to store its response, or a request without a
			// fingerprint or a TryLocker, which always waits.
			if err := cfg.Lock.Lock(storageKey); err != nil {
				return fmt.Errorf("failed to lock: %w", err)
			}
		}
		if !holding {
			held = acquireHeldKeys()
			c.RequestCtx().SetUserValue(localsKeyHeld, held)
		}
		held.keys = append(held.keys, storageKey)

		// Register the in-flight request while its lock is held. The registry is
		// what a probing request reads to decide between waiting and conflict,
		// and it stays until the handler has finished, so a canceled request
		// keeps reporting an operation in flight.
		flight := flights.begin(storageKey, fingerprint)
		defer func() {
			flights.end(storageKey, flight)
			n := len(held.keys) - 1
			held.keys[n] = ""
			held.keys = held.keys[:n]
			if !holding {
				c.RequestCtx().SetUserValue(localsKeyHeld, nil)
				heldKeysPool.Put(held)
			}
			// Unlock runs only as the handler returns, whatever the client did
			// with its connection: a request it canceled still holds the lock
			// for the write it started, so a retry cannot pass while that write
			// is running.
			if err := cfg.Lock.Unlock(storageKey); err != nil {
				log.Errorf("[IDEMPOTENCY] failed to unlock key %q: %v", maskKey(key), err)
			}
		}()

		// Lock acquired. If the idempotency key now is in the storage, get and return the response
		if ok, err := maybeWriteCachedResponse(c, entryKey, fingerprint); err != nil {
			if errors.Is(err, ErrFingerprintMismatch) {
				return err
			}
			return fmt.Errorf("failed to write cached response while locked: %w", err)
		} else if ok {
			return nil
		}

		// The holder of an earlier attempt may have failed to save while this
		// request waited for the lock; do not run the handler now.
		if failed, err := flights.failed(storageKey); failed {
			return fmt.Errorf("an earlier request failed to save its response: %w", err)
		}

		// Earlier middleware runs again on a replay. Count its header lines now,
		// before downstream handlers can overwrite their backing buffers. Only
		// new or changed lines belong in the stored response; counts preserve
		// identical lines that downstream handlers deliberately add again.
		upstream := make(map[string]int)
		for k, v := range c.Response().Header.All() {
			if keepHeader(utils.UnsafeString(k)) {
				upstream[string(k)+"\x00"+string(v)]++
			}
		}

		// Execute the request handler
		if err := c.Next(); err != nil {
			// If the request handler returned an error, return it and skip idempotency
			return err
		}

		// A dropped or hijacked connection is sent nothing, so there is no answer to replay.
		if unsent.Is(c.RequestCtx()) {
			return nil
		}

		// Body reads a stream to its end, maybe never, and keeps a read error as the body. One that
		// declares no length or more than maxStoredStream, or delivers other than it declares, goes out unrecorded.
		if c.Response().IsBodyStream() {
			if n := c.Response().Header.ContentLength(); n < 0 || n > maxStoredStream || !sizedstream.Read(c.Response(), n) {
				return nil
			}
		}

		// Construct response
		res := &response{
			StatusCode:  c.Res().StatusCode(),
			Body:        c.Response().Body(),
			Fingerprint: fingerprint,
		}
		{
			// Read the header lines as the handler wrote them. The response
			// header binder would split values on commas whenever the app sets
			// EnableSplittingOnParsers, turning one Set-Cookie with an Expires
			// date into two broken lines on replay.
			headers := make(map[string][]string)
			for k, v := range c.Response().Header.All() {
				// Judged before the name is copied, so a line that is not
				// kept costs nothing.
				if !keepHeader(utils.UnsafeString(k)) {
					continue
				}
				if line := string(k) + "\x00" + string(v); upstream[line] > 0 {
					upstream[line]--
					continue
				}
				name := string(k)
				headers[name] = append(headers[name], string(v))
			}
			res.Headers = headers
		}

		// Marshal response
		bs, err := res.MarshalMsg(nil)
		if err != nil {
			return fmt.Errorf("failed to marshal response: %w", err)
		}

		// Store response. A context detached from cancellation drives the write:
		// when the client goes away its request context is canceled, but the
		// response has to be recorded anyway, or the next retry with this key
		// would run the business write a second time. A genuine storage failure
		// still returns an error and leaves a tombstone, so nothing is answered
		// as recorded and no later request with this key runs the write again.
		if err := cfg.Storage.SetWithContext(context.WithoutCancel(c.Context()), entryKey, bs, cfg.Lifetime); err != nil {
			saveErr := fmt.Errorf("failed to save response: %w", err)
			flights.fail(storageKey, err, cfg.Lifetime)
			return saveErr
		}

		_ = ctxlocal.Set(c, localsKeyWasPutToCache, true)

		return nil
	}
}

func acquireHeldKeys() *heldKeys {
	if h, ok := heldKeysPool.Get().(*heldKeys); ok {
		return h
	}
	return new(heldKeys)
}
