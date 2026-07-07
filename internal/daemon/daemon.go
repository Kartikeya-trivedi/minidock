// Package daemon is minidockd: the long-running engine that owns images and
// containers and exposes them over the HTTP API defined in internal/api.
//
// It is the architectural heart of the "engine" — the equivalent of dockerd +
// containerd + runc folded together for learning. Containers are supervised
// in-process: each running container is an entry in the `running` map with its
// *container.Process; a goroutine Waits on it and updates on-disk state when it
// exits. (Decoupling supervision from the daemon via a separate shim — so
// containers survive a daemon restart — is a documented TODO.)
package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"minidock/internal/api"
	"minidock/internal/container"
	"minidock/internal/image"
	"minidock/internal/paths"
	"minidock/internal/spec"
	"minidock/internal/state"
	"minidock/internal/storage"
	"minidock/internal/version"
)

// managed is a container currently supervised by this daemon process.
type managed struct {
	proc    *container.Process
	cleanup func() error
	done    chan struct{} // closed when the wait goroutine finishes
}

// Daemon is the engine.
type Daemon struct {
	images *image.Store
	state  *state.Store

	mu      sync.Mutex
	running map[string]*managed
}

// New constructs a Daemon and reconciles stale state from a previous run.
func New() (*Daemon, error) {
	imgs, err := image.Open()
	if err != nil {
		return nil, err
	}
	st, err := state.Open()
	if err != nil {
		return nil, err
	}
	d := &Daemon{images: imgs, state: st, running: map[string]*managed{}}
	d.reconcile()
	return d, nil
}

// reconcile marks containers that the on-disk state still calls "running" as
// stopped: because we supervise in-process, a fresh daemon no longer owns them.
func (d *Daemon) reconcile() {
	list, _ := d.state.List()
	for _, c := range list {
		if c.Status == state.StatusRunning {
			c.Status = state.StatusStopped
			c.Pid = 0
			_ = d.state.Save(c)
		}
	}
}

// Serve starts listening (platform-specific) and serves the API until error.
func (d *Daemon) Serve() error {
	ln, err := listen()
	if err != nil {
		return err
	}
	defer ln.Close()
	fmt.Printf("minidockd %s listening on %s\n", version.Version, listenLabel())
	srv := &http.Server{Handler: d.Handler()}
	return srv.Serve(ln)
}

// Handler builds the router. Go 1.22's ServeMux understands "METHOD /path/{id}"
// patterns, so we get method-aware routing and path variables with no deps.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", d.handlePing)
	mux.HandleFunc("GET /version", d.handleVersion)

	mux.HandleFunc("GET /images/json", d.handleImageList)
	mux.HandleFunc("POST /images/import", d.handleImageImport)
	mux.HandleFunc("POST /images/build", d.handleImageBuild)
	mux.HandleFunc("POST /images/remove", d.handleImageRemove)

	mux.HandleFunc("GET /containers/json", d.handleContainerList)
	mux.HandleFunc("POST /containers/create", d.handleContainerCreate)
	mux.HandleFunc("POST /containers/{id}/start", d.handleContainerStart)
	mux.HandleFunc("POST /containers/{id}/stop", d.handleContainerStop)
	mux.HandleFunc("POST /containers/{id}/kill", d.handleContainerKill)
	mux.HandleFunc("GET /containers/{id}/json", d.handleContainerInspect)
	mux.HandleFunc("GET /containers/{id}/logs", d.handleContainerLogs)
	mux.HandleFunc("POST /containers/{id}/exec", d.handleContainerExec)
	mux.HandleFunc("POST /containers/{id}/remove", d.handleContainerRemove)

	return logRequests(mux)
}

// ----- generic helpers ------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, api.ErrorResponse{Message: err.Error()})
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Printf("%s %s\n", r.Method, r.URL.Path)
		h.ServeHTTP(w, r)
	})
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// resolve expands an exact id or a unique id-prefix to a full container id.
func (d *Daemon) resolve(id string) (string, error) {
	if _, err := d.state.Load(id); err == nil {
		return id, nil
	}
	list, _ := d.state.List()
	match := ""
	for _, c := range list {
		if strings.HasPrefix(c.ID, id) {
			if match != "" {
				return "", fmt.Errorf("ambiguous container id %q", id)
			}
			match = c.ID
		}
	}
	if match == "" {
		return "", fmt.Errorf("no such container: %s", id)
	}
	return match, nil
}

// ----- ping & version -------------------------------------------------------

func (d *Daemon) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (d *Daemon) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, api.VersionResponse{
		Server:     version.Version,
		APIVersion: api.APIVersion,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		Go:         runtime.Version(),
	})
}

// ----- images ---------------------------------------------------------------

func (d *Daemon) handleImageList(w http.ResponseWriter, r *http.Request) {
	imgs, err := d.images.List()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	out := make([]api.ImageSummary, 0, len(imgs))
	for _, i := range imgs {
		out = append(out, api.ImageSummary{
			ID: i.ID, Repo: i.Repo, Tag: i.Tag, Layers: len(i.Layers),
			Created: i.CreatedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, 200, out)
}

func (d *Daemon) handleImageImport(w http.ResponseWriter, r *http.Request) {
	var req api.ImageImportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	img, err := d.images.ImportRootfs(req.TarPath, req.Ref, req.Cmd)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 201, api.ImageSummary{
		ID: img.ID, Repo: img.Repo, Tag: img.Tag, Layers: len(img.Layers),
		Created: img.CreatedAt.Format(time.RFC3339),
	})
}

func (d *Daemon) handleImageBuild(w http.ResponseWriter, r *http.Request) {
	var req api.ImageBuildRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := d.images.Build(req.Minifile, req.Context, req.Tag)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 201, api.BuildResponse{ID: res.Image.ID, Ref: res.Image.Ref(), Steps: res.Steps})
}

func (d *Daemon) handleImageRemove(w http.ResponseWriter, r *http.Request) {
	var req api.ImageRemoveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := d.images.Remove(req.Ref); err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, api.IDResponse{ID: req.Ref})
}

// ----- containers -----------------------------------------------------------

func summary(c *state.Container) api.ContainerSummary {
	return api.ContainerSummary{
		ID: c.ID, Name: c.Name, Image: c.Image, Command: strings.Join(c.Cmd, " "),
		Pid: c.Pid, Status: string(c.Status), ExitCode: c.ExitCode,
		Created: c.CreatedAt.Format(time.RFC3339),
	}
}

func (d *Daemon) handleContainerList(w http.ResponseWriter, r *http.Request) {
	list, err := d.state.List()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	out := make([]api.ContainerSummary, 0, len(list))
	for _, c := range list {
		out = append(out, summary(c))
	}
	writeJSON(w, 200, out)
}

func (d *Daemon) handleContainerCreate(w http.ResponseWriter, r *http.Request) {
	var req api.ContainerCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	img, err := d.images.Get(req.Image)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	cmd := req.Cmd
	if len(cmd) == 0 {
		cmd = img.Cmd
	}
	if len(cmd) == 0 {
		writeErr(w, 400, fmt.Errorf("no command given and image %q has no default CMD", img.Ref()))
		return
	}
	id := newID()
	host := req.Hostname
	if host == "" {
		host = id[:12]
	}
	env := req.Env
	if len(env) == 0 {
		env = img.Env
	}
	c := &state.Container{
		ID: id, Name: req.Name, Image: img.Ref(), Cmd: cmd, Hostname: host, Env: env,
		Resources: spec.Resources{
			MemoryBytes: req.Resources.MemoryBytes,
			CPUMax:      req.Resources.CPUMax,
			PidsMax:     req.Resources.PidsMax,
		},
		Status: state.StatusCreated, CreatedAt: time.Now().UTC(),
	}
	if err := d.state.Save(c); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 201, api.IDResponse{ID: id})
}

func (d *Daemon) handleContainerStart(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if err := d.startContainer(id); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, api.IDResponse{ID: id})
}

// startContainer prepares the rootfs, spawns the container detached, records it
// as running, and launches the wait goroutine that updates state on exit.
func (d *Daemon) startContainer(id string) error {
	c, err := d.state.Load(id)
	if err != nil {
		return fmt.Errorf("no such container: %s", short(id))
	}
	d.mu.Lock()
	_, isRunning := d.running[id]
	d.mu.Unlock()
	if isRunning {
		return fmt.Errorf("container %s is already running", short(id))
	}

	img, err := d.images.Get(c.Image)
	if err != nil {
		return err
	}
	rootfs, cleanup, err := storage.PrepareRootfs(d.images.LayerDirs(img), id)
	if err != nil {
		return err
	}
	logf, err := os.Create(paths.ContainerLog(id))
	if err != nil {
		_ = cleanup()
		return err
	}

	s := spec.Spec{
		ID: id, Name: c.Name, Image: c.Image, Cmd: c.Cmd, Env: c.Env,
		Hostname: c.Hostname, RootfsPath: rootfs, Resources: c.Resources,
	}
	proc, err := container.Spawn(s, logf, logf)
	if err != nil {
		logf.Close()
		_ = cleanup()
		return err
	}

	c.Pid = proc.Pid()
	c.Status = state.StatusRunning
	c.ExitCode = 0
	_ = d.state.Save(c)

	m := &managed{proc: proc, cleanup: cleanup, done: make(chan struct{})}
	d.mu.Lock()
	d.running[id] = m
	d.mu.Unlock()

	go func() {
		code := proc.Wait()
		logf.Close()
		_ = cleanup()
		if cur, err := d.state.Load(id); err == nil {
			cur.Status = state.StatusStopped
			cur.ExitCode = code
			cur.Pid = 0
			_ = d.state.Save(cur)
		}
		d.mu.Lock()
		delete(d.running, id)
		d.mu.Unlock()
		close(m.done)
	}()
	return nil
}

func (d *Daemon) handleContainerStop(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	var req api.StopRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	timeout := req.TimeoutSeconds
	if timeout <= 0 {
		timeout = 10
	}
	d.stopContainer(id, time.Duration(timeout)*time.Second)
	writeJSON(w, 200, api.IDResponse{ID: id})
}

// stopContainer sends SIGTERM, then SIGKILL if the container hasn't exited
// within the grace period. It is a no-op for an already-stopped container.
func (d *Daemon) stopContainer(id string, grace time.Duration) {
	d.mu.Lock()
	m, ok := d.running[id]
	d.mu.Unlock()
	if !ok {
		return
	}
	_ = m.proc.Signal(syscall.SIGTERM)
	select {
	case <-m.done:
	case <-time.After(grace):
		_ = m.proc.Signal(syscall.SIGKILL)
		<-m.done
	}
}

func (d *Daemon) handleContainerKill(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	var req api.KillRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	d.mu.Lock()
	m, ok := d.running[id]
	d.mu.Unlock()
	if !ok {
		writeErr(w, 409, fmt.Errorf("container %s is not running", short(id)))
		return
	}
	if err := m.proc.Signal(parseSignal(req.Signal)); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, api.IDResponse{ID: id})
}

// parseSignal maps a signal name to one of the cross-platform-defined signals.
// (Only TERM/KILL/INT are guaranteed to exist on every Go target; richer signal
// support is a Linux-only extension left as a TODO.)
func parseSignal(name string) os.Signal {
	switch strings.ToUpper(strings.TrimPrefix(name, "SIG")) {
	case "KILL", "9":
		return syscall.SIGKILL
	case "INT", "2":
		return syscall.SIGINT
	default:
		return syscall.SIGTERM
	}
}

func (d *Daemon) handleContainerInspect(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	c, err := d.state.Load(id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, api.ContainerInspect{
		ContainerSummary: summary(c),
		Hostname:         c.Hostname,
		Env:              c.Env,
		Resources: api.ResourcesSpec{
			MemoryBytes: c.Resources.MemoryBytes,
			CPUMax:      c.Resources.CPUMax,
			PidsMax:     c.Resources.PidsMax,
		},
	})
}

func (d *Daemon) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	follow := r.URL.Query().Get("follow") == "1"
	f, err := os.Open(paths.ContainerLog(id))
	if err != nil {
		writeErr(w, 404, fmt.Errorf("no logs for container %s", short(id)))
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			if !follow {
				return
			}
			d.mu.Lock()
			_, stillRunning := d.running[id]
			d.mu.Unlock()
			if !stillRunning {
				// Container has exited; drain any final bytes and finish.
				if n2, _ := f.Read(buf); n2 > 0 {
					_, _ = w.Write(buf[:n2])
				}
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}
		if rerr != nil {
			return
		}
	}
}

func (d *Daemon) handleContainerExec(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	var req api.ExecRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if len(req.Cmd) == 0 {
		writeErr(w, 400, fmt.Errorf("exec: empty command"))
		return
	}
	d.mu.Lock()
	m, ok := d.running[id]
	d.mu.Unlock()
	if !ok {
		writeErr(w, 409, fmt.Errorf("container %s is not running", short(id)))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(200)
	_, _ = container.Exec(m.proc.Pid(), req.Cmd, w, w)
}

func (d *Daemon) handleContainerRemove(w http.ResponseWriter, r *http.Request) {
	id, err := d.resolve(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	d.mu.Lock()
	_, isRunning := d.running[id]
	d.mu.Unlock()
	if isRunning {
		writeErr(w, 409, fmt.Errorf("cannot remove running container %s; stop it first", short(id)))
		return
	}
	if err := d.state.Remove(id); err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, api.IDResponse{ID: id})
}
