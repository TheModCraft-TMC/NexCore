package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Plan says what a replica needs from a finished build. IDs match the preset
// directories (presets/<id>/core.js) the replica uses to serve the package.
type Plan struct {
	Paths []string // relative to the repository root; missing ones are skipped
	// Required lists paths of which at least one must exist after the build.
	Required []string
	// Deps: the server imports packages at runtime, so production
	// node_modules (without dev dependencies) is shipped too.
	Deps bool
}

// SyncPath copies a package directory into the release's web root.
type SyncPath struct{ Src, Dest string }

// Runtime says how a replica serves a package. It mirrors presets/<id>/core.js.
type Runtime struct {
	Sync []SyncPath
	// Command starts the SSR server. When nil the replica serves FileDir with
	// its built-in static file server instead of running Node.
	Command   []string
	Env       []string
	FileDir   string
	DiskCache bool // OpenResty caches SSR HTML on disk (ssr_cache.lua)
}

type Framework struct {
	ID      string
	Configs []string
	Detect  func(root string) bool
	Plan    func(root string) Plan
	Runtime func(root string, port int) Runtime
}

func FrameworkByID(id string) *Framework {
	for i := range Frameworks {
		if Frameworks[i].ID == id {
			return &Frameworks[i]
		}
	}
	return nil
}

func staticRuntime(dir string) func(string, int) Runtime {
	return func(string, int) Runtime { return Runtime{Sync: []SyncPath{{dir, "."}}, FileDir: dir} }
}

func nodeRuntime(public string, script string, extraEnv ...string) func(string, int) Runtime {
	return func(_ string, port int) Runtime {
		return Runtime{
			Sync:      []SyncPath{{public, "."}},
			Command:   []string{"node", script},
			Env:       append([]string{fmt.Sprintf("PORT=%d", port)}, extraEnv...),
			DiskCache: true,
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func nextBuildDir(root string) string {
	isBuild := func(dir string) bool {
		return exists(filepath.Join(root, dir, "BUILD_ID")) ||
			exists(filepath.Join(root, dir, "required-server-files.json")) ||
			exists(filepath.Join(root, dir, "standalone", "server.js"))
	}
	for _, dir := range []string{".next", "dist"} {
		if isBuild(dir) {
			return dir
		}
	}
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != "node_modules" && isBuild(entry.Name()) {
			return entry.Name()
		}
	}
	return ".next"
}

func static(dir string) func(string) Plan {
	return func(string) Plan { return Plan{Paths: []string{dir}, Required: []string{dir}} }
}

var withConfigs = []string{"package.json"}

// Order matters: more specific configs first (same order as cli/frameworks.js).
var Frameworks = []Framework{
	{
		ID:      "nextjs",
		Configs: []string{"next.config.js", "next.config.mjs", "next.config.ts"},
		Plan: func(root string) Plan {
			dir := nextBuildDir(root)
			if exists(filepath.Join(root, dir, "standalone", "server.js")) {
				// Standalone output already contains the traced runtime deps.
				return Plan{
					Paths:    []string{dir + "/standalone", dir + "/static", "public"},
					Required: []string{dir + "/standalone/server.js"},
				}
			}
			return Plan{
				Paths:    append([]string{dir, "public", "next.config.js", "next.config.mjs", "next.config.ts"}, withConfigs...),
				Required: []string{dir + "/BUILD_ID"},
				Deps:     true,
			}
		},
		Runtime: func(root string, port int) Runtime {
			dir := nextBuildDir(root)
			rt := Runtime{
				Sync:      []SyncPath{{"public", "."}, {dir + "/static", "_next/static"}},
				Env:       []string{fmt.Sprintf("PORT=%d", port)},
				DiskCache: true,
			}
			if exists(filepath.Join(root, dir, "standalone", "server.js")) {
				rt.Command = []string{"node", dir + "/standalone/server.js"}
			} else {
				rt.Command = []string{"node_modules/.bin/next", "start", "-p", fmt.Sprint(port)}
			}
			return rt
		},
	},
	{ID: "nuxt", Configs: []string{"nuxt.config.js", "nuxt.config.ts"}, Plan: static(".output"),
		Runtime: nodeRuntime(".output/public", ".output/server/index.mjs", "HOST=127.0.0.1")},
	{
		ID:      "angular",
		Configs: []string{"angular.json"},
		Plan: func(string) Plan {
			return Plan{Paths: append([]string{"dist"}, withConfigs...), Required: []string{"dist/server/server.mjs"}, Deps: true}
		},
		Runtime: nodeRuntime("dist/browser", "dist/server/server.mjs"),
	},
	{ID: "astro", Configs: []string{"astro.config.mjs", "astro.config.js", "astro.config.ts"}, Plan: static("dist"), Runtime: staticRuntime("dist")},
	{ID: "sveltekit", Configs: []string{"svelte.config.js", "svelte.config.ts"}, Plan: static("dist"), Runtime: staticRuntime("dist")},
	{ID: "gatsby", Configs: []string{"gatsby-config.js", "gatsby-config.ts", "gatsby-config.mjs"}, Plan: static("public"), Runtime: staticRuntime("public")},
	{ID: "solidstart", Configs: []string{"app.config.js", "app.config.ts"}, Plan: static(".output"),
		Runtime: nodeRuntime(".output/public", ".output/server/index.mjs", "HOST=127.0.0.1")},
	{
		ID: "remix",
		Detect: func(root string) bool {
			if exists(filepath.Join(root, "remix.config.js")) || exists(filepath.Join(root, "remix.config.ts")) {
				return true
			}
			raw, err := os.ReadFile(filepath.Join(root, "vite.config.ts"))
			return err == nil && strings.Contains(string(raw), "remix")
		},
		Plan: func(string) Plan {
			return Plan{Paths: append([]string{"build", "public"}, withConfigs...), Required: []string{"build/server/index.js"}, Deps: true}
		},
		Runtime: func(_ string, port int) Runtime {
			return Runtime{
				Sync:      []SyncPath{{"build/client", "."}},
				Command:   []string{"node_modules/.bin/remix-serve", "build/server/index.js"},
				Env:       []string{fmt.Sprintf("PORT=%d", port)},
				DiskCache: true,
			}
		},
	},
	{ID: "vue", Configs: []string{"vite.config.js", "vite.config.ts"}, Plan: static("dist"), Runtime: staticRuntime("dist")},
}

func DetectFramework(root string) *Framework {
	for i := range Frameworks {
		fw := &Frameworks[i]
		if fw.Detect != nil {
			if fw.Detect(root) {
				return fw
			}
			continue
		}
		for _, config := range fw.Configs {
			if exists(filepath.Join(root, config)) {
				return fw
			}
		}
	}
	return nil
}

// ResolvePlan returns the existing paths to package, or the missing output.
func ResolvePlan(root string, plan Plan) (paths []string, missing string) {
	found := len(plan.Required) == 0
	for _, required := range plan.Required {
		if exists(filepath.Join(root, required)) {
			found = true
		}
	}
	if !found {
		return nil, strings.Join(plan.Required, " or ")
	}
	candidates := plan.Paths
	if plan.Deps {
		candidates = append(append([]string{}, candidates...), "node_modules")
	}
	seen := map[string]bool{}
	for _, p := range candidates {
		if !seen[p] && exists(filepath.Join(root, p)) {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths, ""
}
