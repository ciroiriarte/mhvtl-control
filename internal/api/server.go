// Package api implements the mhvtl-control REST API.
package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mhvtl-control/internal/apply"
	"mhvtl-control/internal/applyclient"
	"mhvtl-control/internal/changer"
	"mhvtl-control/internal/chleak"
	"mhvtl-control/internal/config"
	"mhvtl-control/internal/hostids"
	"mhvtl-control/internal/ipc"
	"mhvtl-control/internal/media"
	"mhvtl-control/internal/mhvtlbin"
	"mhvtl-control/internal/rawdisk"
)

var startTime = time.Now()

// Config holds the injected dependencies for a Server.
type Config struct {
	// ConfigDir is the directory holding device.conf and library_contents.<id>.
	ConfigDir string
	// Controller sends library commands over the mhvtl message queue (MAP
	// import). Nil means queue access is not configured (503).
	Controller ipc.Controller
	// Changers moves cartridges and reads live library state through each
	// library's SCSI medium changer. Nil means changer access is not
	// configured: mount/unmount return 503 and libraries are not live.
	Changers ChangerService
	// Media creates and edits cartridges (mktape, edit_tape). Nil means media
	// changes are unavailable (503); listing still works.
	Media MediaService
	// DefaultHome is the media home directory of a library whose device.conf
	// entry has none and when mhvtl.conf sets no MHVTL_HOME_PATH.
	DefaultHome string
	// Drives reads tape drive statistics. Nil means statistics are
	// unavailable (503).
	Drives DriveStatsService
	// DriveAttributes writes MAM attributes through a drive. Nil means
	// attribute edits are unavailable (503); reading them still works.
	DriveAttributes DriveAttributeService
	// Nodes resolves the device nodes of changers and drives for GET
	// /libraries. Nil means no nodes are reported.
	Nodes NodeService
	// DiskOptions controls raw-disk enumeration for GET /storage/disks.
	DiskOptions rawdisk.Options
	// Formatter initializes raw disks. Nil means formatting is unavailable (503).
	Formatter rawdisk.Formatter
	// Token, when non-empty, requires a bearer token on /api/v1/* requests.
	Token string
	// CORSOrigin, when non-empty, enables CORS with this allowed origin.
	CORSOrigin string
	// StaticFS, when non-nil, serves the web UI at "/" and "/static/".
	StaticFS fs.FS
	// Version is the daemon's version, reported by GET /system.
	Version string
	// SysRoot is the sysfs mount point POST /config/validate and GET
	// /system read the host's SCSI devices from; empty means /sys.
	SysRoot string
	// TargetRoot is the LIO configfs directory GET /transports reads;
	// empty means transports.DefaultRoot.
	TargetRoot string
	// Capabilities are the host paths GET /config/capabilities inspects.
	Capabilities CapabilityPaths
	// InsecureListen is whether the daemon listens on a non-loopback address
	// without TLS, where configuration writes are refused (plan 4.1).
	InsecureListen bool
	// RequireLoopbackHost refuses requests whose Host is not localhost or a
	// loopback IP. Set when the daemon listens on loopback with no token.
	RequireLoopbackHost bool
	// Vtltape tells whether the installed vtltape has AES-GCM encryption;
	// implemented by *mhvtlbin.Vtltape. Nil means drives report
	// encryption "unknown".
	Vtltape VtltapeService
	// Helper talks to the apply helper, mhvtl-control-apply; implemented by
	// *applyclient.Client. Nil means GET /config/capabilities only checks
	// that its socket exists.
	Helper HelperService
}

// VtltapeService reports what the installed vtltape supports.
type VtltapeService interface {
	GCM() mhvtlbin.GCM
}

var _ VtltapeService = (*mhvtlbin.Vtltape)(nil)

// HelperService is the apply helper surface the API uses.
type HelperService interface {
	// Hello returns the helper's state, one of the applyclient constants.
	Hello(ctx context.Context) (string, error)
	// Do sends a request; applyclient.ErrAbsent means no helper listens.
	Do(ctx context.Context, req apply.Request) (apply.Response, error)
}

var _ HelperService = (*applyclient.Client)(nil)

// ChangerService is the medium-changer surface the API uses; implemented by
// *changer.Manager.
type ChangerService interface {
	Inventory(lib config.Library) (changer.Inventory, error)
	// TryInventory is Inventory, but returns changer.ErrBusy instead of
	// waiting for an operation in progress.
	TryInventory(lib config.Library) (changer.Inventory, error)
	Mount(lib config.Library, driveID int, from changer.Source) (changer.Move, error)
	Unmount(lib config.Library, driveID, toSlot int) (changer.Move, error)
	Transfer(lib config.Library, from, to changer.Location) (changer.Move, error)
	Export(lib config.Library, from changer.ExportSource) (changer.Move, error)
	Store(lib config.Library, barcode string) (changer.Move, error)
}

// NodeService resolves device nodes; implemented by changer.NodeResolver.
type NodeService interface {
	LibraryNodes(lib config.Library) (changer.Nodes, error)
	DriveNodes(d config.Drive) (changer.Nodes, error)
}

var _ NodeService = changer.NodeResolver{}

// MediaService creates and edits cartridges; implemented by media.Tools.
type MediaService interface {
	Create(ctx context.Context, lib int, home string, s media.Spec) error
	Edit(ctx context.Context, lib int, home, barcode string, c media.Change) error
}

var _ MediaService = media.Tools{}

var _ ChangerService = (*changer.Manager)(nil)

// Server is the dependency-injected API server.
type Server struct {
	cfg Config
	// libs serializes the operations that move cartridges or command a
	// library over the queue, per library id. vtllibrary waits for a drive's
	// load/unload reply by reading any message addressed to the library, so
	// a queue command sent while a move into or out of a drive is in flight
	// would be taken as the drive's reply.
	libs keyedMutex
	// homes serializes media creation per home directory, so the check that a
	// barcode is new and mktape cannot interleave with another creation.
	homes keyedMutex
	// metrics caches the last GET /metrics collection.
	metrics metricsCache
	// requests counts handled requests for GET /metrics.
	requests requestCounter
	// live shares each library's live placement among the configuration
	// routes.
	live liveCache
	// hello caches the helper's state for GET /config/capabilities and the
	// write routes.
	hello helloCache
	// service caches the last GET /service answer.
	service serviceCache
	// stages are the change sets the write routes build.
	stages stages
	// now is the clock; time.Now unless a test sets it.
	now func() time.Time
	// fabricsKey keys the opaque version of fabrics.conf the iSCSI routes
	// answer (fabricsVersion). It is made at start and never stored.
	fabricsKey []byte
	// fabricsMu guards fabricsRev, fabricsSeq and fabricsWriting.
	fabricsMu sync.Mutex
	// fabricsRev is part of that version: it advances after every helper
	// call that may have changed fabrics.conf (helperDo), a write of it or
	// a recovery any call but units may run, once it may have reached the
	// helper.
	fabricsRev uint64
	// fabricsSeq advances when such a call starts and when it ends: a
	// version computed while it changed straddles one of them and is not
	// answered.
	fabricsSeq uint64
	// fabricsWriting counts such calls sent to the helper and not
	// answered yet. While one is, no version is answered.
	fabricsWriting int
	// fabricsGate serializes the writes of fabrics.conf the iSCSI routes
	// send the helper, each holding it alone from the read their base
	// comes from to the revision's advance after the answer; every other
	// helper call that may change the file holds it shared (helperDo). A
	// write that finds it held is answered apply_in_progress at once:
	// queued behind another, its base would predate that write, and the
	// helper's validated or conflict would tell whether the file came out
	// byte-identical. Another call that finds it held alone is answered
	// in_progress, never sent: a recovery it ran between the write's read
	// and its helper call would decide the write's outcome the same way.
	fabricsGate sync.RWMutex
	// beforeFabricsHelper, when set, runs in fabricsWrite after the read
	// and before the helper call: a test seam for interleavings, nil
	// otherwise.
	beforeFabricsHelper func()
}

// keyedMutex is a set of mutexes created on first use. Each is a channel
// of capacity one, so a lock can also give up when a context ends.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

func (k *keyedMutex) ch(key string) chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]chan struct{}{}
	}
	l, ok := k.m[key]
	if !ok {
		l = make(chan struct{}, 1)
		k.m[key] = l
	}
	return l
}

// release frees l. Like sync.Mutex's Unlock, releasing a lock not held
// panics rather than blocking.
func release(l chan struct{}) {
	select {
	case <-l:
	default:
		panic("unlock of unlocked library lock")
	}
}

// lock locks the mutex for key and returns its unlock.
func (k *keyedMutex) lock(key string) func() {
	l := k.ch(key)
	l <- struct{}{}
	return func() { release(l) }
}

// lockCtx is lock, giving up with ctx's error when ctx ends first.
func (k *keyedMutex) lockCtx(ctx context.Context, key string) (func(), error) {
	l := k.ch(key)
	select {
	case l <- struct{}{}:
		return func() { release(l) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// lockLibrary serializes cartridge moves and queue commands for library id.
// Callers that need several libraries lock them in ascending id order.
// Unlocking drops the library's shared live read first, so the views read
// the placement the move left rather than the one before it; a read still
// in progress then serves only those already waiting for it.
func (s *Server) lockLibrary(id int) func() {
	unlock := s.libs.lock(strconv.Itoa(id))
	return func() {
		s.live.forget(id)
		unlock()
	}
}

// lockLibraryCtx is lockLibrary, giving up when ctx ends first.
func (s *Server) lockLibraryCtx(ctx context.Context, id int) (func(), error) {
	unlock, err := s.libs.lockCtx(ctx, strconv.Itoa(id))
	if err != nil {
		return nil, err
	}
	return func() {
		s.live.forget(id)
		unlock()
	}, nil
}

// maxBody bounds a JSON request body.
const maxBody = 1 << 20

// decodeJSON decodes the request body into v, refusing bodies over maxBody.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v)
}

// NewServer returns a Server configured with cfg.
func NewServer(cfg Config) *Server {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("mhvtl-control: reading random bytes: " + err.Error())
	}
	return &Server{cfg: cfg, now: time.Now, fabricsKey: key}
}

// Handler builds the route mux and wraps it in the middleware chain
// (recover -> log -> loopbackHost -> cors -> sameOrigin -> auth), returning
// the wrapped handler.
func (s *Server) Handler() http.Handler {
	mux := &routeMux{ServeMux: http.NewServeMux()}

	mux.HandleFunc("GET /api/v1/system", s.handleSystem)
	mux.HandleFunc("GET /api/v1/service", s.handleService)
	mux.HandleFunc("POST /api/v1/service/{action}", s.handleServiceTarget)
	mux.HandleFunc("POST /api/v1/service/libraries/{id}/{action}", s.handleServiceLibrary)
	mux.HandleFunc("GET /api/v1/libraries", s.handleLibraries)
	mux.HandleFunc("POST /api/v1/libraries/{id}/mount", s.handleMount)
	mux.HandleFunc("POST /api/v1/libraries/{id}/unmount", s.handleUnmount)
	mux.HandleFunc("POST /api/v1/libraries/{id}/map/import", s.handleMapImport)
	mux.HandleFunc("POST /api/v1/libraries/{id}/map/export", s.handleMapExport)
	mux.HandleFunc("POST /api/v1/libraries/{id}/map/{action}", s.handleMapAction)
	mux.HandleFunc("POST /api/v1/libraries/{id}/move", s.handleMove)
	mux.HandleFunc("GET /api/v1/libraries/{id}/media", s.handleMediaList)
	mux.HandleFunc("POST /api/v1/libraries/{id}/media", s.handleMediaCreate)
	mux.HandleFunc("PATCH /api/v1/libraries/{id}/media/{barcode}", s.handleMediaEdit)
	mux.HandleFunc("GET /api/v1/libraries/{id}/media/{barcode}/attributes", s.handleMediaAttributes)
	mux.HandleFunc("PATCH /api/v1/libraries/{id}/media/{barcode}/attributes", s.handleMediaAttributesEdit)
	mux.HandleFunc("GET /api/v1/libraries/{id}/drives/{drive}/stats", s.handleDriveStats)
	mux.HandleFunc("GET /api/v1/storage/disks", s.handleDisks)
	mux.HandleFunc("GET /api/v1/transports", s.handleTransports)
	mux.HandleFunc("GET /api/v1/transports/fabrics/status", s.handleFabricsStatus)
	mux.HandleFunc("GET /api/v1/transports/iscsi/config", s.handleISCSIConfig)
	mux.HandleFunc("PATCH /api/v1/transports/iscsi", s.handleISCSIPatch)
	mux.HandleFunc("POST /api/v1/transports/iscsi/bind", s.handleISCSIBind)
	mux.HandleFunc("POST /api/v1/transports/iscsi/unbind", s.handleISCSIUnbind)
	mux.HandleFunc("PATCH /api/v1/transports/{type}", s.handleTransportUnsupported)
	mux.HandleFunc("POST /api/v1/transports/{type}/bind", s.handleTransportUnsupported)
	mux.HandleFunc("POST /api/v1/transports/{type}/unbind", s.handleTransportUnsupported)
	mux.HandleFunc("POST /api/v1/storage/disks/format", s.handleFormat)
	mux.HandleFunc("GET /api/v1/config", s.handleConfig)
	mux.HandleFunc("GET /api/v1/config/capabilities", s.handleConfigCapabilities)
	mux.HandleFunc("GET /api/v1/config/personalities", s.handleConfigPersonalities)
	mux.HandleFunc("GET /api/v1/config/libraries", s.handleConfigLibraries)
	mux.HandleFunc("GET /api/v1/config/libraries/{id}", s.handleConfigLibrary)
	mux.HandleFunc("GET /api/v1/config/libraries/{id}/drives", s.handleConfigDrives)
	mux.HandleFunc("GET /api/v1/config/libraries/{id}/slots", s.handleConfigSlots)
	mux.HandleFunc("POST /api/v1/config/validate", s.handleConfigValidate)
	mux.HandleFunc("POST /api/v1/config/libraries", s.handleConfigLibraryCreate)
	mux.HandleFunc("PATCH /api/v1/config/libraries/{id}", s.handleConfigLibraryPatch)
	mux.HandleFunc("DELETE /api/v1/config/libraries/{id}", s.handleConfigLibraryDelete)
	mux.HandleFunc("POST /api/v1/config/libraries/{id}/drives", s.handleConfigDriveCreate)
	mux.HandleFunc("PATCH /api/v1/config/libraries/{id}/drives/{drive}", s.handleConfigDrivePatch)
	mux.HandleFunc("DELETE /api/v1/config/libraries/{id}/drives/{drive}", s.handleConfigDriveDelete)
	mux.HandleFunc("POST /api/v1/config/libraries/{id}/slots", s.handleConfigSlotsAdd)
	mux.HandleFunc("PATCH /api/v1/config/libraries/{id}/slots/{n}", s.handleConfigSlotPatch)
	mux.HandleFunc("DELETE /api/v1/config/libraries/{id}/slots/{n}", s.handleConfigSlotDelete)
	mux.HandleFunc("PATCH /api/v1/config/system", s.handleConfigSystemPatch)
	mux.HandleFunc("POST /api/v1/config/apply", s.handleConfigApply)
	mux.HandleFunc("GET /api/v1/config/stages/{id}", s.handleConfigStage)
	mux.HandleFunc("DELETE /api/v1/config/stages/{id}", s.handleConfigStageDelete)
	mux.HandleFunc("PUT /api/v1/config/stages/{id}/dispositions/{library}/{barcode}", s.handleConfigDispositionPut)
	mux.HandleFunc("DELETE /api/v1/config/stages/{id}/dispositions/{library}/{barcode}", s.handleConfigDispositionDelete)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /metrics", s.handleMetrics)

	if s.cfg.StaticFS != nil {
		tags := newStaticTags(s.cfg.StaticFS)
		mux.Handle("GET /static/", tags.files(http.FileServerFS(s.cfg.StaticFS)))
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			tags.set(w, "index.html")
			http.ServeFileFS(w, r, s.cfg.StaticFS, "index.html")
		})
	} else {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("mhvtl-control"))
		})
	}

	var h http.Handler = mux
	h = s.auth(h)
	h = s.sameOrigin(h)
	h = s.cors(h)
	h = s.loopbackHost(h)
	h = logging(h, s.requests.add)
	h = recoverMW(h)
	return h
}

// routeMux is a ServeMux that records each matched route's pattern on the
// logging middleware's statusRecorder, so request metrics are labelled by
// pattern ("POST /api/v1/libraries/{id}/mount"), not by path. (Go 1.23's
// Request.Pattern would do this, but go.mod targets 1.22.)
type routeMux struct {
	*http.ServeMux
}

func (m *routeMux) Handle(pattern string, h http.Handler) {
	m.ServeMux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rec, ok := w.(*statusRecorder); ok {
			rec.route = pattern
		}
		h.ServeHTTP(w, r)
	}))
}

func (m *routeMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(h))
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// System describes the host and daemon state.
type System struct {
	Hostname      string     `json:"hostname"`
	OS            string     `json:"os"`
	KernelVersion string     `json:"kernel_version"`
	Architecture  string     `json:"architecture"`
	CPUCount      int        `json:"cpu_count"`
	MemTotalBytes uint64     `json:"mem_total_bytes"`
	MemAvailBytes uint64     `json:"mem_available_bytes"`
	LoadAverage   [3]float64 `json:"load_average"`
	UptimeSeconds float64    `json:"uptime_seconds"`
	// ActiveTransports are local while mhvtl.ko is loaded, and each
	// transport GET /transports finds exporting a LUN.
	ActiveTransports []string `json:"active_transports"`
	Version          string   `json:"version"`
	// KernelCh is the Linux ch driver's reference leak on this host
	// (chleak), read from device.conf and sysfs on each request;
	// KernelChError says why it is incomplete or absent (an unreadable
	// device.conf, for one), without failing the request.
	KernelCh      *chleak.Status `json:"kernel_ch,omitempty"`
	KernelChError string         `json:"kernel_ch_error,omitempty"`
}

func (s *Server) handleSystem(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	sys := collectSystem()
	sys.Version = s.cfg.Version
	sys.ActiveTransports = s.activeTransports()
	sys.KernelCh, sys.KernelChError = s.kernelCh(sys.KernelVersion)
	_ = json.NewEncoder(w).Encode(sys)
}

// kernelCh checks the ch driver leak's conditions for the libraries of
// device.conf. A host or module read that fails still reports what was
// read, with the error.
func (s *Server) kernelCh(release string) (*chleak.Status, string) {
	inv, err := config.LoadInventory(s.cfg.ConfigDir)
	if err != nil {
		return nil, err.Error()
	}
	sysRoot := s.sysRoot()
	host, hostErr := hostids.Read(sysRoot)
	st, err := chleak.Check(sysRoot, release, inv.Libraries, host)
	if err = errors.Join(hostErr, err); err != nil {
		return &st, err.Error()
	}
	return &st, ""
}

func collectSystem() System {
	s := System{
		CPUCount:      runtime.NumCPU(),
		UptimeSeconds: time.Since(startTime).Seconds(),
	}
	s.Hostname, _ = os.Hostname()
	s.OS, s.KernelVersion, s.Architecture = uname()
	s.MemTotalBytes, s.MemAvailBytes = meminfo()
	s.LoadAverage = loadavg()
	return s
}

func utsString(a [65]int8) string {
	b := make([]byte, 0, len(a))
	for _, c := range a {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

func uname() (osName, release, machine string) {
	var u syscall.Utsname
	if err := syscall.Uname(&u); err != nil {
		return
	}
	return utsString(u.Sysname), utsString(u.Release), utsString(u.Machine)
}

func meminfo() (total, avail uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			avail = kb * 1024
		}
	}
	return
}

func loadavg() (l [3]float64) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return
	}
	f := strings.Fields(string(data))
	for i := 0; i < 3 && i < len(f); i++ {
		l[i], _ = strconv.ParseFloat(f[i], 64)
	}
	return
}
