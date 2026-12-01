package cache

import (
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/clocktest"
	"github.com/stretchr/testify/require"
)

// TestTask993_VaryAndCredentialIsolation pins the partitioning the cache fix
// guarantees: a header the key splits by is named on a hit's Vary so a shared
// cache downstream isolates variants, and a credential partition is marked
// private and never shares its body with an anonymous request.
func TestTask993_VaryAndCredentialIsolation(t *testing.T) {
	t.Parallel()
	t.Run("key header variants stay apart and the hit names Vary", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour, KeyHeaders: []string{"X-Tenant"}}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("tenant:" + c.Get("X-Tenant")) })

		acmeMiss := cacheTestCGet(t, app, "/", "X-Tenant", "acme")
		require.Equal(t, cacheMiss, acmeMiss.cache)
		require.Equal(t, "tenant:acme", acmeMiss.body)
		acmeHit := cacheTestCGet(t, app, "/", "X-Tenant", "acme")
		require.Equal(t, cacheHit, acmeHit.cache)
		require.Equal(t, "tenant:acme", acmeHit.body)
		require.Contains(t, acmeHit.header.Get(fiber.HeaderVary), "X-Tenant")
		require.Contains(t, acmeHit.header.Get(fiber.HeaderCacheControl), "public, max-age=")

		otherMiss := cacheTestCGet(t, app, "/", "X-Tenant", "other")
		require.Equal(t, cacheMiss, otherMiss.cache)
		require.Equal(t, "tenant:other", otherMiss.body)
		otherHit := cacheTestCGet(t, app, "/", "X-Tenant", "other")
		require.Equal(t, cacheHit, otherHit.cache)
		require.Equal(t, "tenant:other", otherHit.body)
		acmeAgain := cacheTestCGet(t, app, "/", "X-Tenant", "acme")
		require.Equal(t, cacheHit, acmeAgain.cache)
		require.Equal(t, "tenant:acme", acmeAgain.body)
	})

	t.Run("credential key partitions are private and anonymous stays separate", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour, KeyCredentialHeaders: []string{"X-Api-Key"}}))
		app.Get("/me", func(c fiber.Ctx) error {
			if key := c.Get("X-Api-Key"); key != "" {
				return c.SendString("key:" + key)
			}
			return c.SendString("anonymous")
		})

		aliceMiss := cacheTestCGet(t, app, "/me", "X-Api-Key", "alice")
		require.Equal(t, cacheMiss, aliceMiss.cache)
		require.Equal(t, "key:alice", aliceMiss.body)
		aliceHit := cacheTestCGet(t, app, "/me", "X-Api-Key", "alice")
		require.Equal(t, cacheHit, aliceHit.cache)
		require.Equal(t, "key:alice", aliceHit.body)
		require.True(t, strings.HasPrefix(aliceHit.header.Get(fiber.HeaderCacheControl), privateMaxAge))
		require.Contains(t, aliceHit.header.Get(fiber.HeaderVary), "X-Api-Key")

		bobMiss := cacheTestCGet(t, app, "/me", "X-Api-Key", "bob")
		require.Equal(t, cacheMiss, bobMiss.cache)
		require.Equal(t, "key:bob", bobMiss.body)

		anonMiss := cacheTestCGet(t, app, "/me")
		require.Equal(t, cacheMiss, anonMiss.cache)
		require.Equal(t, "anonymous", anonMiss.body)
		anonHit := cacheTestCGet(t, app, "/me")
		require.Equal(t, cacheHit, anonHit.cache)
		require.Equal(t, "anonymous", anonHit.body)
		require.True(t, strings.HasPrefix(anonHit.header.Get(fiber.HeaderCacheControl), privateMaxAge))

		aliceAgain := cacheTestCGet(t, app, "/me", "X-Api-Key", "alice")
		require.Equal(t, cacheHit, aliceAgain.cache)
		require.Equal(t, "key:alice", aliceAgain.body)
	})
}

// TestTask993_ExpiredEntryRefreshesToNewContent drives the injected clock past the
// TTL: the expired entry is refreshed through the handler and the new result is
// what is served and cached afterwards; the old body is never replayed.
func TestTask993_ExpiredEntryRefreshesToNewContent(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Now())
	var calls atomic.Int32
	app := fiber.New()
	app.Use(New(Config{Expiration: time.Second, clock: clock.Now}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("v" + strconv.Itoa(int(calls.Add(1))))
	})

	first := cacheTestCGet(t, app, "/")
	require.Equal(t, cacheMiss, first.cache)
	require.Equal(t, "v1", first.body)
	second := cacheTestCGet(t, app, "/")
	require.Equal(t, cacheHit, second.cache)
	require.Equal(t, "v1", second.body)

	clock.Add(2 * time.Second)
	refreshed := cacheTestCGet(t, app, "/")
	require.Equal(t, cacheMiss, refreshed.cache)
	require.Equal(t, "v2", refreshed.body)

	after := cacheTestCGet(t, app, "/")
	require.Equal(t, cacheHit, after.cache)
	require.Equal(t, "v2", after.body)
}
