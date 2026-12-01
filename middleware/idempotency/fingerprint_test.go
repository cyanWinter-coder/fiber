package idempotency

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secondKey is another syntactically valid idempotency key, distinct from validKey.
const secondKey = "11111111-1111-1111-1111-111111111111"

// fingerprintConfig is the config the fingerprint tests share: the default
// fingerprint function, a map storage and the in-memory locker, which probes
// in-flight keys through TryLock.
func fingerprintConfig(extra ...func(*Config)) Config {
	cfg := Config{
		Storage:             &storagetest.Memory{},
		Lock:                NewMemoryLock(),
		RequestFingerprint:  DefaultRequestFingerprint,
		KeepResponseHeaders: []string{"X-Order"},
	}
	for _, apply := range extra {
		apply(&cfg)
	}
	return cfg
}

// fingerprintPost sends a POST to route carrying the key and the body, and
// returns the response and its body.
func fingerprintPost(t *testing.T, app *fiber.App, route, key, body string) (resp *http.Response, bodyText string) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming the returned response and body payload for clarity
	t.Helper()
	req := httptest.NewRequest(fiber.MethodPost, route, strings.NewReader(body))
	req.Header.Set(ConfigDefault.KeyHeader, key)
	resp = apptest.Do(t, app, req, fiber.TestConfig{Timeout: 5 * time.Second})
	return resp, apptest.Body(t, resp)
}

// Test_DefaultRequestFingerprint pins that the fingerprint follows the method,
// the target including the query, and the body, and nothing else: another
// header value or another call must not change it.
func Test_DefaultRequestFingerprint(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var seen []string
	app.Use(New(Config{
		Storage:            &storagetest.Memory{},
		Lock:               &stubLock{},
		RequestFingerprint: func(c fiber.Ctx) string { seen = append(seen, DefaultRequestFingerprint(c)); return seen[len(seen)-1] },
	}))
	app.Post("/orders", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusCreated) })

	fp := func(trace string) string {
		req := httptest.NewRequest(fiber.MethodPost, "/orders?shop=1", strings.NewReader(`{"item":"book"}`))
		req.Header.Set(ConfigDefault.KeyHeader, validKey)
		if trace != "" {
			req.Header.Set("X-Trace", trace)
		}
		apptest.Expect(t, app, req, fiber.StatusCreated)
		return seen[len(seen)-1]
	}

	first := fp("")
	require.Len(t, first, 64, "a SHA-256 digest is 32 bytes, hex-encoded")
	require.Equal(t, first, fp("a"), "headers are not part of the fingerprint")
	require.Equal(t, first, fp("b"))

	require.NotEqual(t, first, fingerprintAt(t, app, fiber.MethodPost, "/orders?shop=2", `{"item":"book"}`), "the query is part of it")
	require.NotEqual(t, first, fingerprintAt(t, app, fiber.MethodPost, "/orders?shop=1", `{"item":"pen"}`), "the body is part of it")
	require.NotEqual(t, first, fingerprintAt(t, app, fiber.MethodPut, "/orders?shop=1", `{"item":"book"}`), "the method is part of it")
}

// fingerprintAt runs one request through app with the given parts and returns
// the fingerprint the middleware computed for it.
func fingerprintAt(t *testing.T, app *fiber.App, method, target, body string) string {
	t.Helper()
	var got string
	app.Use(func(c fiber.Ctx) error {
		got = DefaultRequestFingerprint(c)
		return c.Next()
	})
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set(ConfigDefault.KeyHeader, secondKey)
	apptest.Do(t, app, req, fiber.TestConfig{Timeout: 5 * time.Second})
	return got
}

// Test_New_Fingerprint_Replay pins the happy path: an identical retry replays
// the stored status, headers and body and runs the handler once.
func Test_New_Fingerprint_Replay(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(fingerprintConfig()))
	var calls atomic.Int32
	app.Post("/orders", func(c fiber.Ctx) error {
		calls.Add(1)
		c.Set("X-Order", "1001")
		return c.Status(fiber.StatusCreated).SendString("receipt")
	})

	for range 2 {
		resp, body := fingerprintPost(t, app, "/orders", validKey, `{"item":"book"}`)
		require.Equal(t, fiber.StatusCreated, resp.StatusCode)
		require.Equal(t, "receipt", body)
		require.Equal(t, "1001", resp.Header.Get("X-Order"))
	}
	require.Equal(t, int32(1), calls.Load())
}

// Test_New_Fingerprint_Mismatch pins that reusing a key for another request
// once the first response is stored answers 409 and never runs the handler for
// the second request, whether the difference is the body, the route or the query.
func Test_New_Fingerprint_Mismatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		secondRoute string
		secondBody  string
	}{
		{name: "different body", secondRoute: "/orders", secondBody: `{"item":"pen"}`},
		{name: "different route", secondRoute: "/orders/9", secondBody: `{"item":"book"}`},
		{name: "different query", secondRoute: "/orders?shop=2", secondBody: `{"item":"book"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(fingerprintConfig()))
			var calls atomic.Int32
			handler := func(c fiber.Ctx) error { calls.Add(1); return c.SendStatus(fiber.StatusCreated) }
			app.Post("/orders", handler)
			app.Post("/orders/9", handler)

			first, _ := fingerprintPost(t, app, "/orders", validKey, `{"item":"book"}`)
			require.Equal(t, fiber.StatusCreated, first.StatusCode)

			resp, body := fingerprintPost(t, app, tc.secondRoute, validKey, tc.secondBody)
			require.Equal(t, fiber.StatusConflict, resp.StatusCode)
			require.Contains(t, body, ErrFingerprintMismatch.Message)
			require.Equal(t, int32(1), calls.Load(), "the conflicting request never runs the handler")
		})
	}
}

// Test_New_Fingerprint_Disabled pins that an instance without
// RequestFingerprint keeps the key-alone behavior: a different body replays
// the original response instead of conflicting.
func Test_New_Fingerprint_Disabled(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: NewMemoryLock()}))
	var calls atomic.Int32
	app.Post("/orders", func(c fiber.Ctx) error { calls.Add(1); return c.SendString("first") })

	resp, body := fingerprintPost(t, app, "/orders", validKey, "one")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "first", body)
	resp, body = fingerprintPost(t, app, "/orders", validKey, "two")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "first", body)
	require.Equal(t, int32(1), calls.Load())
}

// Test_New_Fingerprint_EmptyOptOut pins that a fingerprint function returning
// the empty string opts the request out of conflict detection.
func Test_New_Fingerprint_EmptyOptOut(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{
		Storage:            &storagetest.Memory{},
		Lock:               NewMemoryLock(),
		RequestFingerprint: func(fiber.Ctx) string { return "" },
	}))
	var calls atomic.Int32
	app.Post("/orders", func(c fiber.Ctx) error { calls.Add(1); return c.SendString("first") })

	_, body := fingerprintPost(t, app, "/orders", validKey, "one")
	require.Equal(t, "first", body)
	_, body = fingerprintPost(t, app, "/orders", validKey, "two")
	require.Equal(t, "first", body)
	require.Equal(t, int32(1), calls.Load())
}

// Test_New_Fingerprint_Concurrent pins that same-key requests while the first
// is running are split by fingerprint: an identical one waits and replays, a
// different one is refused with 409 before its handler runs, and the business
// write happens exactly once.
func Test_New_Fingerprint_Concurrent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(fingerprintConfig()))
	var calls atomic.Int32
	firstEntered := make(chan struct{})
	release := make(chan struct{})
	app.Post("/orders", func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			close(firstEntered)
			<-release
		}
		return c.Status(fiber.StatusCreated).SendString("receipt")
	})

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		resp, body := fingerprintPost(t, app, "/orders", validKey, `{"item":"book"}`)
		assert.Equal(t, fiber.StatusCreated, resp.StatusCode)
		assert.Equal(t, "receipt", body)
	}()
	apptest.Recv(t, firstEntered, 5*time.Second, "the first request did not reach the handler")

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			resp, body := fingerprintPost(t, app, "/orders", validKey, `{"item":"book"}`)
			assert.Equal(t, fiber.StatusCreated, resp.StatusCode)
			assert.Equal(t, "receipt", body)
		})
	}
	conflicts := make(chan struct{}, 3)
	for range 3 {
		wg.Go(func() {
			resp, body := fingerprintPost(t, app, "/orders", validKey, `{"item":"pen"}`)
			assert.Equal(t, fiber.StatusConflict, resp.StatusCode)
			assert.Contains(t, body, ErrRequestInFlight.Message)
			conflicts <- struct{}{}
		})
	}

	// The conflicting requests answer while the first is still in the handler.
	for range 3 {
		apptest.Recv(t, conflicts, 5*time.Second, "a conflicting request did not answer")
	}
	require.Equal(t, int32(1), calls.Load(), "the conflicts ran no handler")

	close(release)
	wg.Wait()
	apptest.Recv(t, firstDone, 5*time.Second, "the first request did not finish")
	require.Equal(t, int32(1), calls.Load(), "only the first request ever ran the business write")

	// After completion, a different request is refused from the stored entry too.
	resp, body := fingerprintPost(t, app, "/orders", validKey, `{"item":"pen"}`)
	require.Equal(t, fiber.StatusConflict, resp.StatusCode)
	require.Contains(t, body, ErrFingerprintMismatch.Message)
	require.Equal(t, int32(1), calls.Load())
}

// Test_New_StorageSetFailure_NoSecondWrite pins both halves of the storage
// contract: the request whose save failed is answered with a 500 rather than a
// recorded success, and the waiter and retries that follow fail instead of
// running the handler a second time.
func Test_New_StorageSetFailure_NoSecondWrite(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(fingerprintConfig(func(cfg *Config) {
		cfg.Storage = storagetest.New().SetErr(storagetest.OpSet, "*", errors.New("redis down"))
	})))
	var calls atomic.Int32
	app.Post("/orders", func(c fiber.Ctx) error { calls.Add(1); return c.SendString("receipt") })

	firstEntered := make(chan struct{})
	release := make(chan struct{})
	app.Post("/slow", func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			close(firstEntered)
			<-release
		}
		return c.SendString("receipt")
	})

	// A waiter arrives while the first request holds the key.
	waiterDone := make(chan *http.Response, 1)
	go func() {
		resp, _ := fingerprintPost(t, app, "/slow", validKey, `{"item":"book"}`)
		waiterDone <- resp
	}()
	apptest.Recv(t, firstEntered, 5*time.Second, "the first request did not reach the handler")

	// A request for another key is untouched by the failure: its own save fails
	// too, but the two do not share a tombstone.
	resp, body := fingerprintPost(t, app, "/orders", secondKey, `{"item":"book"}`)
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	require.Contains(t, body, "failed to save response")
	require.Equal(t, int32(2), calls.Load(), "the other key ran its own handler")

	close(release)
	waited := apptest.Recv(t, waiterDone, 5*time.Second, "the waiter never answered")
	require.Equal(t, fiber.StatusInternalServerError, waited.StatusCode)

	// Retries after the failed request keep failing instead of writing again.
	for range 2 {
		resp, body = fingerprintPost(t, app, "/slow", validKey, `{"item":"book"}`)
		require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		require.Contains(t, body, "failed to save its response")
	}
	require.Equal(t, int32(2), calls.Load(), "one call per key, none retried")
}

// Test_New_StorageSetFailure_TombstoneExpires pins that a failed key opens
// again once its Lifetime passes: the tombstone is not a permanent block.
func Test_New_StorageSetFailure_TombstoneExpires(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	const lifetime = 2 * time.Second
	failing := storagetest.New().SetErr(storagetest.OpSet, "*", errors.New("redis down"))
	app.Use(New(Config{
		Storage:            failing,
		Lock:               NewMemoryLock(),
		Lifetime:           lifetime,
		RequestFingerprint: DefaultRequestFingerprint,
	}))
	var calls atomic.Int32
	app.Post("/orders", func(c fiber.Ctx) error { calls.Add(1); return c.SendString("receipt") })

	resp, _ := fingerprintPost(t, app, "/orders", validKey, "one")
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)

	// Once the storage recovers and the tombstone has aged out, the key works.
	time.Sleep(lifetime + time.Second)
	failing.ClearErrs()
	resp, body := fingerprintPost(t, app, "/orders", validKey, "one")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "receipt", body)
	require.Equal(t, int32(2), calls.Load())
}

// Test_New_StorageWrite_IgnoresCanceledContext pins that the final storage
// write runs on a context detached from the request's cancellation: a storage
// that honors context cancellation still accepts the response of a request
// whose context was canceled inside the handler.
func Test_New_StorageWrite_IgnoresCanceledContext(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := &storagetest.Memory{HonorContext: true}
	app.Use(New(Config{
		Storage:            store,
		Lock:               NewMemoryLock(),
		RequestFingerprint: DefaultRequestFingerprint,
	}))
	app.Post("/orders", func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(c.Context())
		cancel()
		c.SetContext(ctx)
		return c.SendString("receipt")
	})

	resp, body := fingerprintPost(t, app, "/orders", validKey, "one")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "receipt", body)
	require.Len(t, store.Calls(storagetest.OpSet), 1)
	require.False(t, store.Calls(storagetest.OpSet)[0].Canceled, "the write reached the storage on an uncanceled context")
}

// Test_New_CanceledClient_KeepsLock pins the requirement named in the brief:
// a client that disconnects while its write is running neither unlocks the key
// nor stops the handler. The retry that follows waits for the running handler
// and receives its stored response instead of starting a second write.
func Test_New_CanceledClient_KeepsLock(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(fingerprintConfig()))
	var calls atomic.Int32
	handlerEntered := make(chan struct{})
	release := make(chan struct{})
	app.Post("/orders", func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			close(handlerEntered)
			<-release
		}
		return c.Status(fiber.StatusCreated).SendString("receipt")
	})

	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	conn := apptest.Dial(t, ln)
	_, err := fmt.Fprintf(conn, "POST /orders HTTP/1.1\r\nHost: example.com\r\n%s: %s\r\nContent-Length: 3\r\n\r\none",
		ConfigDefault.KeyHeader, validKey)
	require.NoError(t, err)
	apptest.Recv(t, handlerEntered, 5*time.Second, "the handler did not start")

	// The client gives up while the business write is still running.
	require.NoError(t, conn.Close())

	retryDone := make(chan struct{})
	go func() {
		defer close(retryDone)
		resp, body := fingerprintPost(t, app, "/orders", validKey, "one")
		assert.Equal(t, fiber.StatusCreated, resp.StatusCode)
		assert.Equal(t, "receipt", body)
	}()

	// The retry must not have started a second handler call while the first runs.
	require.Never(t, func() bool { return calls.Load() > 1 }, 200*time.Millisecond, 20*time.Millisecond)

	close(release)
	apptest.Recv(t, retryDone, 5*time.Second, "the retry never answered")
	require.Equal(t, int32(1), calls.Load(), "the canceled request kept its lock until the write finished")
}

// Test_MemoryLock_TryLock pins the non-blocking probe directly: a free key is
// taken, a held key reports false without waiting, and after Unlock it is free
// again.
func Test_MemoryLock_TryLock(t *testing.T) {
	t.Parallel()
	l := NewMemoryLock()
	var _ TryLocker = l

	acquired, err := l.TryLock("a")
	require.NoError(t, err)
	require.True(t, acquired)

	acquired, err = l.TryLock("a")
	require.NoError(t, err)
	require.False(t, acquired, "a held key is reported, not waited on")

	acquired, err = l.TryLock("b")
	require.NoError(t, err)
	require.True(t, acquired, "the cap is per key")
	require.NoError(t, l.Unlock("b"))

	require.NoError(t, l.Unlock("a"))
	acquired, err = l.TryLock("a")
	require.NoError(t, err)
	require.True(t, acquired, "an unlocked key is free again")
	require.NoError(t, l.Unlock("a"))
	require.Empty(t, l.keys)
}

// Test_inFlight_TombstoneExpiry pins the failure tombstone lifecycle directly,
// including the expiry check that drops an aged entry.
func Test_inFlight_TombstoneExpiry(t *testing.T) {
	t.Parallel()
	f := &inFlight{}
	boom := errors.New("boom")
	f.fail("k", boom, 50*time.Millisecond)

	failed, err := f.failed("k")
	require.True(t, failed)
	require.ErrorIs(t, err, boom)

	require.Eventually(t, func() bool {
		stillFailed, checkErr := f.failed("k")
		return !stillFailed && checkErr == nil
	}, time.Second, 5*time.Millisecond)

	var ok bool
	ok, err = f.failed("other")
	require.False(t, ok)
	require.NoError(t, err)
}

// Test_New_Fingerprint_BlocksWithoutTryLocker pins that a locker without
// TryLock keeps the wait-and-replay behavior for concurrent identical
// requests: the in-flight probe is optional and nothing deadlocks without it.
func Test_New_Fingerprint_BlocksWithoutTryLocker(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{
		Storage:            &storagetest.Memory{},
		Lock:               &blockingOnlyLocker{Locker: NewMemoryLock()},
		RequestFingerprint: DefaultRequestFingerprint,
	}))
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	app.Post("/orders", func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return c.Status(fiber.StatusCreated).SendString("receipt")
	})

	done := make(chan string, 2)
	go func() {
		_, body := fingerprintPost(t, app, "/orders", validKey, "one")
		done <- body
	}()
	apptest.Recv(t, entered, 5*time.Second, "the first request did not enter the handler")
	go func() {
		_, body := fingerprintPost(t, app, "/orders", validKey, "one")
		done <- body
	}()
	close(release)
	require.Equal(t, "receipt", apptest.Recv(t, done, 5*time.Second, "first request"))
	require.Equal(t, "receipt", apptest.Recv(t, done, 5*time.Second, "waiting request"))
	require.Equal(t, int32(1), calls.Load())
}

// blockingOnlyLocker hides the TryLock method of the locker it wraps, so the
// middleware falls back to the blocking Lock path.
type blockingOnlyLocker struct{ Locker }

// Test_New_Fingerprint_ReplayAfterStreamUnrecorded pins that a response the
// middleware cannot store, such as an unsized stream, leaves neither an entry
// nor a tombstone: the retry runs the handler again rather than failing.
func Test_New_Fingerprint_ReplayAfterStreamUnrecorded(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(fingerprintConfig()))
	var calls atomic.Int32
	app.Post("/orders", func(c fiber.Ctx) error {
		calls.Add(1)
		return c.SendStream(strings.NewReader("receipt"))
	})

	for range 2 {
		resp, _ := fingerprintPost(t, app, "/orders", validKey, "one")
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
	}
	require.Equal(t, int32(2), calls.Load())
}
