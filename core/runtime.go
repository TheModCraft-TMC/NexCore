package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// active is one running release: its SSR process (or built-in static server)
// on one of the two alternating ports.
type active struct {
	id       string
	javaHome string
	port     int
	cmd      *exec.Cmd
	static   *http.Server
	exited   chan struct{}
}

// ReplicaRuntime swaps releases without downtime: the new release starts on
// the other port, OpenResty is reloaded once it answers, then the old one
// stops. Each release has its own web root, so the SSR cache resets with it.
type ReplicaRuntime struct {
	cfg *ReplicaConfig

	mu       sync.Mutex
	current  *active
	nginx    *exec.Cmd
	stopping atomic.Bool
}

func NewReplicaRuntime(cfg *ReplicaConfig) *ReplicaRuntime { return &ReplicaRuntime{cfg: cfg} }

func (rt *ReplicaRuntime) releaseDir(id string) string {
	return filepath.Join(rt.cfg.DataDir, "releases", id)
}

func (rt *ReplicaRuntime) Running() bool {
	return rt.CurrentID() != ""
}

func (rt *ReplicaRuntime) CurrentID() string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.current == nil {
		return ""
	}
	return rt.current.id
}

func (rt *ReplicaRuntime) Activate(id string, m Manifest, javaHome string) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	fw := FrameworkByID(m.Framework)
	dir := rt.releaseDir(id)
	app, www := filepath.Join(dir, "app"), filepath.Join(dir, "www")
	port := rt.cfg.Port
	if rt.current != nil && rt.current.port == port {
		port = rt.cfg.Port + 1
	}
	runtime := fw.Runtime(app, port)
	if len(runtime.Command) > 0 && runtime.Command[0] == "java" {
		if javaHome == "" {
			return fmt.Errorf("%s needs a Java runtime", fw.ID)
		}
		command := append([]string{filepath.Join(javaHome, "bin", "java")}, rt.cfg.JavaOpts...)
		runtime.Command = append(command, runtime.Command[1:]...)
	}

	if err := buildWebRoot(app, www, runtime.Sync); err != nil {
		return fmt.Errorf("preparing static files: %w", err)
	}
	next, err := startServer(id, app, port, runtime)
	if err != nil {
		return err
	}
	next.javaHome = javaHome
	if err := waitReady(port, next.exited, rt.cfg.HealthPath, rt.cfg.ReadyTimeout); err != nil {
		next.stop()
		return err
	}
	if err := rt.writeNginx(fw.NginxPreset(), www, port, runtime.DiskCache); err != nil {
		next.stop()
		return err
	}
	if err := rt.reloadNginx(); err != nil {
		next.stop()
		return err
	}

	previous := rt.current
	rt.current = next
	log.Printf("[replica] serving %s %s on OpenResty -> :%d", m.Framework, short(m.Commit), port)
	if previous != nil {
		go func() {
			time.Sleep(5 * time.Second) // let in-flight requests finish
			previous.stop()
			if previous.id != id {
				os.RemoveAll(rt.releaseDir(previous.id))
			}
		}()
	}
	rt.pruneReleases(id, previous)
	rt.pruneRuntimes(next, previous)
	return nil
}

// pruneRuntimes removes cached Java runtimes no running release uses.
func (rt *ReplicaRuntime) pruneRuntimes(current, previous *active) {
	keep := map[string]bool{}
	for _, a := range []*active{current, previous} {
		if a != nil && a.javaHome != "" {
			keep[filepath.Dir(a.javaHome)] = true
		}
	}
	dir := filepath.Join(rt.cfg.DataDir, "runtimes")
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !keep[path] {
			os.RemoveAll(path)
		}
	}
}

func (rt *ReplicaRuntime) pruneReleases(keep string, previous *active) {
	entries, _ := os.ReadDir(filepath.Join(rt.cfg.DataDir, "releases"))
	for _, entry := range entries {
		name := entry.Name()
		if name == keep || (previous != nil && name == previous.id) {
			continue
		}
		os.RemoveAll(filepath.Join(rt.cfg.DataDir, "releases", name))
	}
}

func (rt *ReplicaRuntime) Stop() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.current != nil {
		rt.current.stop()
		rt.current = nil
	}
	if rt.nginx != nil && rt.nginx.Process != nil {
		rt.stopping.Store(true)
		rt.nginx.Process.Signal(syscall.SIGQUIT)
	}
}

// ─── Static files ─────────────────────────────────────────────────────────────

func buildWebRoot(app, www string, paths []SyncPath) error {
	os.RemoveAll(www)
	if err := os.MkdirAll(www, 0o755); err != nil {
		return err
	}
	for _, p := range paths {
		src := filepath.Join(app, p.Src)
		if !exists(src) {
			continue
		}
		if err := copyTree(src, filepath.Join(www, p.Dest)); err != nil {
			return err
		}
	}
	cache := filepath.Join(www, "__ssr_cache__")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return err
	}
	// OpenResty workers run as nobody and write the SSR cache.
	if u, err := user.Lookup("nobody"); err == nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		os.Chown(cache, uid, gid)
	}
	return nil
}

// copyTree hard-links files where possible (same filesystem) and copies
// otherwise. Symlinks were validated to stay inside the package on extraction.
func copyTree(src, dest string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dest, rel)
		info, err := os.Stat(path) // follows symlinks
		if err != nil {
			return nil
		}
		if info.IsDir() {
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		os.Remove(target)
		if err := os.Link(path, target); err == nil {
			return nil
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ─── Framework server ─────────────────────────────────────────────────────────

func startServer(id, app string, port int, runtime Runtime) (*active, error) {
	a := &active{id: id, port: port, exited: make(chan struct{})}
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	if runtime.Command == nil {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		a.static = &http.Server{Handler: http.FileServer(http.Dir(filepath.Join(app, runtime.FileDir))), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			a.static.Serve(listener)
			close(a.exited)
		}()
		return a, nil
	}

	name := runtime.Command[0]
	if strings.Contains(name, "/") && !filepath.IsAbs(name) {
		name = filepath.Join(app, name) // a binary shipped in the package
		if !exists(name) {
			return nil, fmt.Errorf("package has no %s", runtime.Command[0])
		}
	}
	cmd := exec.Command(name, runtime.Command[1:]...)
	cmd.Dir = app
	cmd.Env = append(os.Environ(), runtime.Env...)
	cmd.Env = append(cmd.Env, "HOST=127.0.0.1", "HOSTNAME=127.0.0.1", "NODE_ENV=production")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pipe, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", runtime.Command[0], err)
	}
	a.cmd = cmd
	go func() {
		scanner := bufio.NewScanner(pipe)
		for scanner.Scan() {
			log.Printf("[app:%d] %s", port, scanner.Text())
		}
	}()
	go func() {
		err := cmd.Wait()
		log.Printf("[replica] app server on :%d exited: %v", port, err)
		close(a.exited)
	}()
	return a, nil
}

func (a *active) stop() {
	if a.static != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		a.static.Shutdown(ctx)
		return
	}
	if a.cmd != nil && a.cmd.Process != nil {
		syscall.Kill(-a.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-a.exited:
		case <-time.After(30 * time.Second):
			syscall.Kill(-a.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}

// waitReady waits until the new server accepts TCP connections and, when
// healthPath is set, answers it with a 2xx status.
func waitReady(port int, exited <-chan struct{}, healthPath string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deadline := time.Now().Add(timeout)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return fmt.Errorf("app server exited before becoming ready on :%d", port)
		default:
		}
		if conn, err := net.DialTimeout("tcp", addr, 400*time.Millisecond); err == nil {
			conn.Close()
			if healthPath == "" {
				return nil
			}
			if res, err := client.Get("http://" + addr + healthPath); err == nil {
				res.Body.Close()
				if res.StatusCode >= 200 && res.StatusCode < 300 {
					return nil
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if healthPath != "" {
		return fmt.Errorf("app server on :%d did not answer %s with 2xx within %s", port, healthPath, timeout)
	}
	return fmt.Errorf("app server did not listen on :%d within %s", port, timeout)
}

// ─── OpenResty ────────────────────────────────────────────────────────────────

const mainConf = `worker_processes  auto;
error_log  /dev/stderr warn;
events {
    worker_connections  1024;
}
http {
    include       mime.types;
    default_type  application/octet-stream;
    sendfile        on;
    keepalive_timeout  65;
    server_tokens   off;
    include sites-enabled/*;
}
`

// RenderNginx merges base.conf, the preset block and (for SSR frameworks) the
// Lua cache writer, like cli/server.js does for legacy runners.
func RenderNginx(nginxDir, presetsDir, framework, www string, port int, diskCache bool) (string, error) {
	base, err := os.ReadFile(filepath.Join(nginxDir, "base.conf"))
	if err != nil {
		return "", err
	}
	preset, err := os.ReadFile(filepath.Join(presetsDir, framework, "nginx.conf"))
	if err != nil {
		return "", err
	}
	lua := ""
	if diskCache {
		raw, err := os.ReadFile(filepath.Join(nginxDir, "ssr_cache.lua"))
		if err != nil {
			return "", err
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			lines[i] = "        " + line
		}
		lua = "proxy_set_header Accept-Encoding \"\";\n        # ── Lua SSR cache writer (ssr_cache.lua) ──\n        body_filter_by_lua_block {\n" + strings.Join(lines, "\n") + "\n        }"
	}
	conf := strings.Replace(string(base), "__PRESET_BLOCK__", strings.TrimSpace(string(preset)), 1)
	conf = strings.Replace(conf, "__LUA_BLOCK__", lua, 1)
	conf = strings.NewReplacer(
		"__OUTPUT_DIR__", www,
		"__CACHE_DIR__", filepath.Join(www, "__ssr_cache__"),
		"__PORT__", strconv.Itoa(port),
	).Replace(conf)
	return conf, nil
}

func (rt *ReplicaRuntime) writeNginx(framework, www string, port int, diskCache bool) error {
	conf, err := RenderNginx(rt.cfg.NginxDir, rt.cfg.PresetsDir, framework, www, port, diskCache)
	if err != nil {
		return err
	}
	sites := filepath.Join(rt.cfg.ConfDir, "sites-enabled")
	if err := os.MkdirAll(sites, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(rt.cfg.ConfDir, "nginx.conf"), []byte(mainConf), 0o644); err != nil {
		return err
	}
	site := filepath.Join(sites, "default")
	previous, _ := os.ReadFile(site)
	if err := os.WriteFile(site, []byte(conf), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command(rt.cfg.OpenResty, "-t", "-q").CombinedOutput(); err != nil {
		os.WriteFile(site, previous, 0o644)
		return fmt.Errorf("generated OpenResty config is invalid: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func (rt *ReplicaRuntime) reloadNginx() error {
	if rt.nginx != nil {
		return rt.nginx.Process.Signal(syscall.SIGHUP) // graceful reload
	}
	cmd := exec.Command(rt.cfg.OpenResty, "-g", "daemon off;")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting OpenResty: %w", err)
	}
	rt.nginx = cmd
	go func() {
		err := cmd.Wait()
		if rt.stopping.Load() {
			return
		}
		// Without OpenResty nothing is served: exit so the container restarts.
		log.Fatalf("[replica] OpenResty stopped unexpectedly: %v", err)
	}()
	return nil
}
