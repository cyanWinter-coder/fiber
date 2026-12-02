// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"errors"
	"testing"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

var errTestMount = errors.New("test mount error")

// mountTableKeys returns the appList keys of app, under its lock.
func mountTableKeys(t *testing.T, app *App) []string {
	t.Helper()
	app.mutex.Lock()
	defer app.mutex.Unlock()
	keys := make([]string, 0, len(app.mountFields.appList))
	for key := range app.mountFields.appList {
		keys = append(keys, key)
	}
	return keys
}

// Test_App_Mount_NormalizesPrefixLikeARoute pins that a mount prefix is put
// through the same normalizeRoutePattern call a route registration uses, so two
// spellings of one prefix on a case-insensitive app share one mount-table key
// instead of leaving a node the lookup never produces.
func Test_App_Mount_NormalizesPrefixLikeARoute(t *testing.T) {
	t.Parallel()
	first := New()
	first.Get("/one", func(c Ctx) error { return c.SendString("one") })
	second := New()
	second.Get("/two", func(c Ctx) error { return c.SendString("two") })

	app := New()
	app.Use("/API/", first)
	app.Use("/api", second)

	// Both spellings fold onto the single prettified key; the root key ("") is
	// the app itself.
	require.ElementsMatch(t, []string{"", "/api"}, mountTableKeys(t, app))

	// Both mounted apps keep reachable routes under either spelling.
	apptest.ExpectBody(t, app, "/api/one", StatusOK, "one")
	apptest.ExpectBody(t, app, "/API/two", StatusOK, "two")
}

// Test_App_Mount_DifferentCaseSensitivity keeps the parametric, wildcard and
// literal matching compatible when the parent and the mounted app disagree on
// CaseSensitive: the parent's rules normalize the prefix, the sub-app's own
// routes keep theirs.
func Test_App_Mount_DifferentCaseSensitivity(t *testing.T) {
	t.Parallel()
	sub := New(Config{CaseSensitive: true})
	sub.Get("/Doe", func(c Ctx) error { return c.SendString("sub") })
	sub.Get("/:id", func(c Ctx) error { return c.SendString("param:" + c.Params("id")) })
	sub.Get("/files/*", func(c Ctx) error { return c.SendString("wild:" + c.Params("*1")) })

	app := New() // case-insensitive
	app.Use("/API", sub)

	// The sub-app's literal keeps its case through the case-insensitive prefix.
	apptest.ExpectBody(t, app, "/api/doe", StatusOK, "sub")
	apptest.ExpectBody(t, app, "/api/Doe", StatusOK, "sub")
	// A normal parameter route still matches.
	apptest.ExpectBody(t, app, "/api/42", StatusOK, "param:42")
	// A wildcard still spans the tail.
	apptest.ExpectBody(t, app, "/api/files/a/b", StatusOK, "wild:a/b")
}

// Test_App_Mount_KeepsEscapedPrefix verifies that normalizing the mount key
// does not strip an escape: a literal colon prefix still covers its literal
// path and is not mistaken for a parameter.
func Test_App_Mount_KeepsEscapedPrefix(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/doe", func(c Ctx) error { return c.SendString("sub") })

	app := New()
	app.Use(`/v1\:admin`, sub)

	apptest.ExpectBody(t, app, "/v1:admin/doe", StatusOK, "sub")
	// The escaped colon is a literal byte, so the parameter spelling is not covered.
	apptest.Expect(t, app, "/v1/doe", StatusNotFound)
}

// Test_App_Mount_HookFailureChangesNothing verifies that a mount whose OnMount
// hook fails leaves both the mount table and the method stacks as they were.
func Test_App_Mount_HookFailureChangesNothing(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/doe", func(c Ctx) error { return c.SendString("sub") })
	sub.Hooks().OnMount(func(*App) error { return errTestMount })

	app := New()
	app.Get("/own", func(c Ctx) error { return c.SendString("own") })
	before := mountTableKeys(t, app)

	require.Panics(t, func() { app.Use("/api", sub) })

	require.ElementsMatch(t, before, mountTableKeys(t, app))
	apptest.ExpectBody(t, app, "/own", StatusOK, "own")
	apptest.Expect(t, app, "/api/doe", StatusNotFound)
}

// Test_App_Mount_SelfMountChangesNothing verifies the self-mount guard runs
// before any table or stack change.
func Test_App_Mount_SelfMountChangesNothing(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/own", func(c Ctx) error { return c.SendString("own") })
	before := mountTableKeys(t, app)

	require.Panics(t, func() { app.Use("/self", app) })
	require.ElementsMatch(t, before, mountTableKeys(t, app))
	apptest.ExpectBody(t, app, "/own", StatusOK, "own")
}

// Test_App_Unmount verifies that unmounting reverses a mount in full, both
// before startup (only the placeholder exists) and after it (the sub-app's
// routes have been cloned into the live stacks).
func Test_App_Unmount(t *testing.T) {
	t.Parallel()
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "before startup", true: "after startup"}[started], func(t *testing.T) {
			t.Parallel()
			sub := New()
			sub.Get("/doe", func(c Ctx) error { return c.SendString("sub") })

			app := New()
			app.Get("/own", func(c Ctx) error { return c.SendString("own") })
			app.Use("/api", sub)

			if started {
				apptest.ExpectBody(t, app, "/api/doe", StatusOK, "sub")
			}

			app.Unmount("/api")

			apptest.Expect(t, app, "/api/doe", StatusNotFound)
			apptest.ExpectBody(t, app, "/own", StatusOK, "own")
			require.ElementsMatch(t, []string{""}, mountTableKeys(t, app))

			// The placeholder route is gone from every method stack.
			for _, stack := range app.Stack() {
				for _, route := range stack {
					require.NotEqual(t, "/api", route.path)
				}
			}
		})
	}
}

// Test_App_Unmount_NormalizedSpelling verifies Unmount resolves the prefix with
// the same normalization the mount used, so a different case or a trailing
// slash still finds the mount.
func Test_App_Unmount_NormalizedSpelling(t *testing.T) {
	t.Parallel()
	for _, unmountPath := range []string{"/API", "/api/"} {
		t.Run(unmountPath, func(t *testing.T) {
			t.Parallel()
			sub := New()
			sub.Get("/doe", func(c Ctx) error { return c.SendString("sub") })

			app := New()
			app.Use("/api", sub)
			app.Unmount(unmountPath)

			apptest.Expect(t, app, "/api/doe", StatusNotFound)
			require.ElementsMatch(t, []string{""}, mountTableKeys(t, app))
		})
	}
}

// Test_App_Unmount_Nested removes a mount that brought its own sub-mounted
// apps, and confirms the nested routes and prefixes go with it while the
// parent's routes remain.
func Test_App_Unmount_Nested(t *testing.T) {
	t.Parallel()
	leaf := New()
	leaf.Get("/leaf", func(c Ctx) error { return c.SendString("leaf") })
	mid := New()
	mid.Use("/leaf", leaf)
	mid.Get("/mid", func(c Ctx) error { return c.SendString("mid") })

	app := New()
	app.Get("/own", func(c Ctx) error { return c.SendString("own") })
	app.Use("/api", mid)

	apptest.ExpectBody(t, app, "/api/mid", StatusOK, "mid")
	apptest.ExpectBody(t, app, "/api/leaf/leaf", StatusOK, "leaf")

	app.Unmount("/api")

	apptest.Expect(t, app, "/api/mid", StatusNotFound)
	apptest.Expect(t, app, "/api/leaf/leaf", StatusNotFound)
	apptest.ExpectBody(t, app, "/own", StatusOK, "own")
}

// Test_App_Unmount_UnknownPanics verifies that unmounting an absent prefix
// panics and leaves the tables untouched.
func Test_App_Unmount_UnknownPanics(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/doe", func(c Ctx) error { return c.SendString("sub") })

	app := New()
	app.Get("/own", func(c Ctx) error { return c.SendString("own") })
	app.Use("/api", sub)
	before := mountTableKeys(t, app)

	require.Panics(t, func() { app.Unmount("/nope") })
	require.ElementsMatch(t, before, mountTableKeys(t, app))
	apptest.ExpectBody(t, app, "/api/doe", StatusOK, "sub")
	apptest.ExpectBody(t, app, "/own", StatusOK, "own")
}

// Test_App_Unmount_TrailingSlashAndWildcard verifies the ordinary matching
// contracts still hold after an unrelated mount is removed: trailing-slash
// tolerance (non-strict) and wildcard tail capture.
func Test_App_Unmount_TrailingSlashAndWildcard(t *testing.T) {
	t.Parallel()
	other := New()
	other.Get("/x", func(c Ctx) error { return c.SendString("other") })

	app := New()
	app.Get("/item", func(c Ctx) error { return c.SendString("item") })
	app.Get("/files/*", func(c Ctx) error { return c.SendString("wild:" + c.Params("*1")) })
	app.Use("/other", other)
	app.Unmount("/other")

	// Trailing slash still tolerates the extra slash off strict routing.
	apptest.ExpectBody(t, app, "/item/", StatusOK, "item")
	// The wildcard still captures the tail.
	apptest.ExpectBody(t, app, "/files/a/b", StatusOK, "wild:a/b")
	apptest.Expect(t, app, "/other/x", StatusNotFound)
}

// Test_App_Mount_RemovalRestoresParentRoutes is the task's narrative end to end:
// a mount spelled with a repeated prefix and a different case strategy serves its
// param and wildcard routes, and removing it makes the parent's own routes under
// the same prefix answer again.
func Test_App_Mount_RemovalRestoresParentRoutes(t *testing.T) {
	t.Parallel()
	app := New() // default: case-insensitive, non-strict
	app.Get("/api/legacy", func(c Ctx) error { return c.SendString("parent-legacy") })
	app.Get("/api/item/:id", func(c Ctx) error { return c.SendString("parent-item:" + c.Params("id")) })

	sub := New(Config{CaseSensitive: true})
	sub.Get("/Doe", func(c Ctx) error { return c.SendString("sub-doe") })
	sub.Get("/users/:id", func(c Ctx) error { return c.SendString("sub-user:" + c.Params("id")) })
	sub.Get("/files/*", func(c Ctx) error { return c.SendString("sub-wild:" + c.Params("*1")) })
	app.Use("/API", sub)

	apptest.ExpectBody(t, app, "/api/Doe", StatusOK, "sub-doe")
	apptest.ExpectBody(t, app, "/API/doe", StatusOK, "sub-doe")
	apptest.ExpectBody(t, app, "/api/users/7", StatusOK, "sub-user:7")
	apptest.ExpectBody(t, app, "/api/files/a/b/c", StatusOK, "sub-wild:a/b/c")
	// The parent's routes registered before the mount keep answering.
	apptest.ExpectBody(t, app, "/api/legacy", StatusOK, "parent-legacy")
	apptest.ExpectBody(t, app, "/api/item/9", StatusOK, "parent-item:9")

	// Unmount under a differently spelled normalization; the mount's clones go,
	// the parent's original routes stay.
	app.Unmount("/api/")
	apptest.Expect(t, app, "/api/Doe", StatusNotFound)
	apptest.Expect(t, app, "/api/users/7", StatusNotFound)
	apptest.Expect(t, app, "/api/files/a/b/c", StatusNotFound)
	apptest.ExpectBody(t, app, "/api/legacy", StatusOK, "parent-legacy")
	apptest.ExpectBody(t, app, "/api/item/9", StatusOK, "parent-item:9")
	require.ElementsMatch(t, []string{""}, mountTableKeys(t, app))
}

// Test_App_Mount_StrictCaseSensitivePrefix pins normalization on a strict,
// case-sensitive parent: a trailing slash in the mount spelling folds to the
// key the same way registration folds a use prefix, the uppercase prefix still
// matches its exact case, and the lowercase spelling does not.
func Test_App_Mount_StrictCaseSensitivePrefix(t *testing.T) {
	t.Parallel()
	app := New(Config{CaseSensitive: true, StrictRouting: true})
	sub := New(Config{CaseSensitive: false})
	sub.Get("/root", func(c Ctx) error { return c.SendString("sub-root") })
	sub.Get("/p/:id", func(c Ctx) error { return c.SendString("p:" + c.Params("id")) })
	app.Use("/API/", sub)

	apptest.ExpectBody(t, app, "/API/root", StatusOK, "sub-root")
	apptest.ExpectBody(t, app, "/API/p/42", StatusOK, "p:42")
	apptest.Expect(t, app, "/api/root", StatusNotFound)

	app.Unmount("/API")
	apptest.Expect(t, app, "/API/root", StatusNotFound)
	require.ElementsMatch(t, []string{""}, mountTableKeys(t, app))
}

// Test_App_Unmount_GroupPrefix removes a mount registered through a group via
// the root app and the fully composed prefix.
func Test_App_Unmount_GroupPrefix(t *testing.T) {
	t.Parallel()
	app := New()
	group := app.Group("/v1")
	sub := New()
	sub.Get("/doe", func(c Ctx) error { return c.SendString("doe") })
	group.Use("/api", sub)

	apptest.ExpectBody(t, app, "/v1/api/doe", StatusOK, "doe")
	app.Unmount("/v1/api")
	apptest.Expect(t, app, "/v1/api/doe", StatusNotFound)
	require.ElementsMatch(t, []string{""}, mountTableKeys(t, app))
}

// Test_App_Unmount_RemountBeforeStartup verifies the same prefix can host a new
// app after an unmount that happened before the first request, so the startup
// expansion sees the current mount table.
func Test_App_Unmount_RemountBeforeStartup(t *testing.T) {
	t.Parallel()
	first := New()
	first.Get("/x", func(c Ctx) error { return c.SendString("first") })
	second := New()
	second.Get("/x", func(c Ctx) error { return c.SendString("second") })

	app := New()
	app.Use("/api", first)
	app.Unmount("/api")
	app.Use("/api", second)

	apptest.ExpectBody(t, app, "/api/x", StatusOK, "second")
	require.ElementsMatch(t, []string{"", "/api"}, mountTableKeys(t, app))
}
