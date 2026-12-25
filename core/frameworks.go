package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	// Preset names the presets/<dir>/nginx.conf to use (default: ID).
	Preset string
	// Kind selects the builder image: node (default), java, go or rust.
	Kind string
}

// BuildKind is the kind of builder that builds this framework.
func (f *Framework) BuildKind() string {
	if f.Kind == "" {
		return "node"
	}
	return f.Kind
}

// JobPlan says how a build is split into builder jobs for the replica
// platforms: one platform-independent job ("any"), or one job per platform
// that must run on a builder of that platform (native) or may run anywhere
// (cross-compiled).
func (f *Framework) JobPlan() (portable, native bool) {
	switch f.BuildKind() {
	case "java":
		return true, false // the jar runs on a pinned JRE per platform
	case "go":
		return false, false // CGO_ENABLED=0 cross-compiles for every platform
	case "rust":
		return false, true
	}
	// Static sites are platform independent; Node servers may load native
	// addons, so they are built on each platform.
	return f.Runtime("", 0).Command == nil, true
}

// binaryRuntime runs the compiled ./app; it must listen on $PORT.
func binaryRuntime(_ string, port int) Runtime {
	return Runtime{Command: []string{"./app"}, Env: []string{fmt.Sprintf("PORT=%d", port)}}
}

func (f *Framework) NginxPreset() string {
	if f.Preset != "" {
		return f.Preset
	}
	return f.ID
}

// ─── Spring Boot ──────────────────────────────────────────────────────────────

func fileContains(path, needle string) bool {
	raw, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(raw), needle)
}

var nonBootJar = regexp.MustCompile(`-(plain|sources|javadoc|tests|test-fixtures)\.jar$`)

// FindBootJar returns the single runnable jar in dir (relative to root).
func FindBootJar(root, dir string) (string, error) {
	matches, _ := filepath.Glob(filepath.Join(root, dir, "*.jar"))
	var jars []string
	for _, m := range matches {
		if info, err := os.Lstat(m); err == nil && info.Mode().IsRegular() && !nonBootJar.MatchString(m) {
			rel, _ := filepath.Rel(root, m)
			jars = append(jars, filepath.ToSlash(rel))
		}
	}
	if len(jars) != 1 {
		return "", fmt.Errorf("expected exactly one runnable jar in %s, found %d %v", dir, len(jars), jars)
	}
	return jars[0], nil
}

func springPlan(dir string) func(string) Plan {
	return func(root string) Plan {
		jar, err := FindBootJar(root, dir)
		if err != nil {
			return Plan{Required: []string{dir + "/<one runnable jar>"}}
		}
		return Plan{Paths: []string{jar}, Required: []string{jar}}
	}
}

// springRuntime runs the jar on loopback with graceful shutdown. "java" is
// replaced by the replica with the verified JRE plus JAVA_OPTS.
func springRuntime(dir string) func(string, int) Runtime {
	return func(root string, port int) Runtime {
		jar, _ := FindBootJar(root, dir)
		return Runtime{
			Command: []string{"java", "-jar", jar,
				fmt.Sprintf("--server.port=%d", port),
				"--server.address=127.0.0.1",
				"--server.shutdown=graceful",
				"--spring.lifecycle.timeout-per-shutdown-phase=20s",
			},
			Env: []string{fmt.Sprintf("SERVER_PORT=%d", port)},
		}
	}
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

// Order matters: more specific first. Spring Boot comes first because Spring
// projects may also carry frontend tooling (e.g. a root vite.config.ts).
var Frameworks = []Framework{
	{
		ID: "spring-maven", Preset: "proxy", Kind: "java",
		Detect: func(root string) bool {
			return fileContains(filepath.Join(root, "pom.xml"), "spring-boot")
		},
		Plan:    springPlan("target"),
		Runtime: springRuntime("target"),
	},
	{
		ID: "spring-gradle", Preset: "proxy", Kind: "java",
		Detect: func(root string) bool {
			return fileContains(filepath.Join(root, "build.gradle.kts"), "org.springframework.boot") ||
				fileContains(filepath.Join(root, "build.gradle"), "org.springframework.boot")
		},
		Plan:    springPlan("build/libs"),
		Runtime: springRuntime("build/libs"),
	},
	// Go and Rust services before frontends: they may carry a UI toolchain.
	{ID: "go", Preset: "proxy", Kind: "go", Configs: []string{"go.mod"}, Runtime: binaryRuntime},
	{ID: "rust", Preset: "proxy", Kind: "rust", Configs: []string{"Cargo.toml"}, Runtime: binaryRuntime},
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
