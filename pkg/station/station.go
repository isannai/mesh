package station

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/isannai/mesh/pkg/engine/manifest"
	"github.com/isannai/mesh/pkg/glog"
	"github.com/isannai/mesh/pkg/installclient"
	"github.com/isannai/mesh/pkg/setup"
	"github.com/isannai/mesh/pkg/station/queue"
	"github.com/isannai/mesh/pkg/tunnel"
	"github.com/quic-go/quic-go"
)

// Provider serves inference services over a plain HTTP server; isannd fronts it
// (terminates TLS + reverse-proxies). The legacy direct-serve QUIC transport was
// removed with the app-mesh migration.
type Provider struct {
	*tunnel.Base

	// Cached static hardware spec
	hwStatic     *setup.HardwareSpec
	hwStaticOnce sync.Once

	// Installer client for spawning installer processes
	InstallClient *installclient.InstallClient

	// Register delta tracking — keeps last-sent snapshot of static fields so
	// subsequent registers can omit unchanged ones.
	regMu   sync.Mutex
	regSeq  uint64
	regSent bool // true after first FullSync sent
	// lastMetrics is the previous metrics summary, kept only to avoid logging
	// the same line every second. See pushMetricsBatch.
	lastMetrics string
	lastEmblem  string
	lastVersion string
	lastBinHash string
	lastLAddr   string
	lastHWHash  string // simple hash of marshaled hardware

	// TPM challenge response (pending, sent in next heartbeat)
	tpmMu       sync.Mutex
	tpmResponse []byte

	// Service lifecycle state machine (keyed by service name).
	svcStateMu sync.Mutex
	svcStates  map[string]serviceState

	// Wakes runFullSyncLoop early when RV hints a resync (e.g. RV restart
	// invalidated our session). Non-blocking send; a full channel means a
	// resync is already pending and that's fine.
	resyncCh chan struct{}

	// Phase 7 of queue migration: Provider-owned job queue + HTTP routes.
	// queueMgr / storage may be nil in legacy mode (engine-runner still owns
	// the queue); jobsHandler is built only when queueMgr is non-nil. It serves
	// the HTTP mux (Register) and the /svc/{service}/v1/jobs* door
	// (HandleServiceProxy).
	queueMgr    *queue.Manager
	storage     *queue.Storage
	jobsHandler *JobsHandler

	// pictureRuleFor replaces pictureRule (tests: no manifest on disk).
	pictureRuleFor func(svcName string) (arch string, picture bool)

	// Phase 3 event-driven heartbeat: queue lifecycle hooks (job started /
	// completed / failed) post a wake signal here. runHeartbeatLoop selects
	// on this alongside the periodic ticker, so RV sees state changes within
	// ~ms instead of waiting for the next 5s tick. Buffered=1 with non-blocking
	// send semantics — multiple changes within one tick collapse into one wake.
	heartbeatNowCh chan struct{}

	// metricsBatcher coalesces queue lifecycle callbacks into one
	// service_event frame per debounce window. A single tick that fires
	// for sd-api, llm-api, and vllm-api in quick succession used to send
	// three separate frames — now they collapse into one frame whose
	// MetricsBatch carries all three rows.
	metricsBatchMu    sync.Mutex
	metricsBatchTimer *time.Timer

	// isanndCli — single shared TCP NLB client to isannd's rv-control
	// listener. Lazy-initialised on first use via isanndClient(). Sharing
	// across register / heartbeat / metrics goroutines means one TCP conn
	// per backend (not three) — RV's last-writer-wins controlConns map
	// would otherwise close earlier conns whenever a new hello arrives.
	isanndCliMu sync.Mutex
	isanndCli   *tunnel.IsanndClient

	// pingIntervalSec / registerIntervalSec — RV-dictated cadence (set on
	// each register_ack via OnPush callback). 0 = not yet received → loop
	// falls back to the fallback* constants in rendezvous.go (used while
	// RV is unreachable or has not yet acked). Atomic so the running
	// loops can pick up changes between ticks without a lock.
	pingIntervalSec     atomic.Int32
	registerIntervalSec atomic.Int32

	// rejectBackoffUntilMs — unix-ms until which need_register-driven
	// re-registers back off, set when RV returns an admission-denied error.
	// Stops a credential-less node from FullSync-spamming the RV every
	// heartbeat under protected mode. 0 = no backoff.
	rejectBackoffUntilMs atomic.Int64
}

// isanndClient returns the shared IsanndClient, creating it on first call.
// Subsequent callers reuse the same TCP socket to isannd's rv-control.
func (p *Provider) isanndClient() *tunnel.IsanndClient {
	p.isanndCliMu.Lock()
	defer p.isanndCliMu.Unlock()
	if p.isanndCli == nil {
		p.isanndCli = tunnel.NewIsanndClient(p.Cfg.OutboundGateway.URL(), p.Cfg.OutboundGateway.ControlHostPort())
	}
	return p.isanndCli
}

// serviceState tracks the most recent event pushed for a given service, so
// the provider does not re-announce the same state.
type serviceState struct {
	phase     string // "starting" | "ready" | "stopped"
	childPID  int
	model     string
	updatedAt time.Time
}

// New creates a new Provider.
func New(base *tunnel.Base) *Provider {
	return &Provider{
		Base:           base,
		InstallClient:  installclient.New(),
		svcStates:      make(map[string]serviceState),
		resyncCh:       make(chan struct{}, 1),
		heartbeatNowCh: make(chan struct{}, 1),
	}
}

// requestRegister asks the register loop to send a register frame now rather
// than at the next scheduled one. Non-blocking: a full channel means one is
// already pending. Safe to call from any goroutine.
func (p *Provider) requestRegister() {
	if p == nil || p.resyncCh == nil {
		return
	}
	select {
	case p.resyncCh <- struct{}{}:
	default:
	}
}

// NotifyJobChange wakes the heartbeat loop so the next packet flushes
// within milliseconds of a job state transition (queued/started/done/
// failed). Non-blocking: a full channel means a wake is already pending.
// Safe to call from any goroutine, including from inside queue locks
// (no IO performed here).
func (p *Provider) NotifyJobChange() {
	if p == nil || p.heartbeatNowCh == nil {
		return
	}
	select {
	case p.heartbeatNowCh <- struct{}{}:
	default:
	}
}

// Run starts the provider (QUIC listener).
func (p *Provider) Run(ctx context.Context) error {
	// Propagate the conf-declared isannd base URL to the package-level
	// pollServiceViaIsannd helper. Defaults to http://127.0.0.1:8443 when
	// the conf leaves it blank — works for the standard same-host setup.
	SetIsanndProbeBaseURL(p.Cfg.OutboundGateway.URL())

	// Cache static hardware spec once (replaces what the old register
	// loop did in its first iteration).
	p.initStaticHardware()

	// Phase 2B: backend → isannd internal API. Register / ping / metrics 모두
	// /internal/rv/* 로 forward. isannd 가 RV TCP control 연결 보유.
	p.startIsanndForwarder(ctx)
	p.startPingLoop(ctx)
	p.startServiceStatusLoop(ctx)

	// Phase 1-C: lifecycle watcher pushes service_event frames on state
	// transitions via the isannd client.
	go p.runServiceWatcher(ctx)

	// Progress callback wiring used to live here — engine-runner POSTed
	// parser progress events to a localhost listener. Engine-runner was
	// retired; progress now arrives through isannd's Docker log capture
	// (host file → fsnotify → parser → metrics). The plumbing for that
	// lands with the DockerDriver batch.

	// Phase 7 of queue migration: build per-service Queue infrastructure
	// (Manager + Storage + Factory). Idempotent — initQueueSubsystem returns
	// nil pieces when the conf has not opted in. Workers spin up lazily on
	// first GetOrCreate.
	p.queueMgr, p.storage = initQueueSubsystem(ctx, p.Cfg, p.PackagesDir, func(name, event, jobID string, pending, running int) {
		p.Log.Log(glog.Lifecycle, "[station] queue: svc=%s event=%s job=%s pending=%d running=%d",
			name, event, jobID, pending, running)
		// received는 큐 진입만 알리고 heartbeat 푸시는 생략 — 곧 started로
		// 갈아엎히는 짧은 윈도우라 RV 입장에선 noise. started/completed/failed
		// 만 푸시해도 RunningJobID + TotalJobsDone이 정확히 갱신됨.
		if event == "received" {
			return
		}
		p.NotifyJobChange()
		// Event-driven metrics push — debounce 100ms so a burst of
		// callbacks (e.g. all services transition at the same tick)
		// collapses into one batched service_event frame instead of
		// N separate frames.
		p.notifyMetricsChange(ctx)
		_ = name // kept for log clarity at callsites; batch carries all rows
	})
	if p.storage != nil {
		p.Log.Log(glog.Lifecycle, "[station] queue storage at %s (ttl=%ds)",
			p.Cfg.Queue.OutputDir, p.Cfg.Queue.OutputTTLSec)
	}
	if p.queueMgr != nil {
		// Snapshot Cfg.Services so JobsHandler resolves service names without
		// holding CfgMu on every request. Snapshot is refreshed only when the
		// provider restarts — Cfg.Services is treated as static at runtime.
		p.CfgMu.RLock()
		svcs := append([]setup.ServiceEntry(nil), p.Cfg.Services...)
		p.CfgMu.RUnlock()
		p.jobsHandler = NewJobsHandler(p.queueMgr, p.storage, svcs, p.apiSpecFor, p.engineDown)
		p.Log.Log(glog.Lifecycle, "[station] jobs handler ready (%d services)", len(svcs))
	}

	// Legacy 60s UDP JSON register path removed — FullSync (signed, 24h)
	// plus the 1 Hz heartbeat cover registration and liveness without the
	// unsigned legacy channel.

	// Plain HTTP server — receives reverse-proxied requests from isannd
	// (which has terminated TLS). Same role broker's http.go serves: expose
	// jobs handler + admin status to external callers (broker dispatching
	// jobs to this provider, UI polling status, etc.).
	httpMux := http.NewServeMux()
	if p.jobsHandler != nil {
		p.jobsHandler.Register(httpMux)
	}
	// /provider/* — the read-only routes (stream.go), through a bufStream
	// adapter that captures the raw HTTP/1.1 response and replays it onto the
	// HTTP ResponseWriter. /installer/* and /service/* had no handler left and
	// are no longer mounted (SEC-16).
	httpMux.HandleFunc("/provider/", p.HandleProviderHTTP)
	httpMux.HandleFunc("/svc/", p.HandleServiceProxy)
	// Auto-wire reload — isannd POSTs here after docker create/start/restart so a
	// newly-installed engine is served without restarting station.
	httpMux.HandleFunc("/internal/reload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		if err := p.Reload(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{
		Addr:              p.Cfg.ListenAddr,
		Handler:           httpMux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	p.Log.Log(glog.Lifecycle, "[station] HTTP on %s (TLS terminates at isannd)", p.Cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("provider HTTP listen: %w", err)
	}
	return nil
}

// Reload re-derives the service set (apps/ engines auto-wire + station.json
// overrides, via tunnel.LoadConfig) and swaps it live, so an engine installed or
// started after station boot is served without a restart. Only `services` is
// swapped — listen_addr / mode / queue stay put. In-flight jobs are unaffected
// (SetServices is a guarded pointer swap). Called by the /internal/reload door
// (isannd triggers it after docker create/start/restart).
func (p *Provider) Reload() error {
	p.CfgMu.RLock()
	path := p.Cfg.ConfigFile
	p.CfgMu.RUnlock()
	if path == "" {
		return fmt.Errorf("no config file to reload")
	}
	fresh, err := tunnel.LoadConfig(path) // re-derives apps/ engines + merges station.json
	if err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	p.CfgMu.Lock()
	p.Cfg.Services = fresh.Services
	p.CfgMu.Unlock()
	if p.jobsHandler != nil {
		p.jobsHandler.SetServices(fresh.Services)
	}
	p.Log.Log(glog.Lifecycle, "[station] reloaded services (%d) — auto-wire", len(fresh.Services))
	return nil
}

// bufStream is a no-network quic.Stream adapter backed by a byte buffer.
// stream.go's handlers write a raw HTTP/1.1 response (status line + headers
// + body) into it; HandleProviderHTTP then parses that buffer with
// http.ReadResponse and replays it onto the http.ResponseWriter.
type bufStream struct {
	*bytes.Buffer
}

func (b *bufStream) StreamID() quic.StreamID            { return 0 }
func (b *bufStream) CancelRead(_ quic.StreamErrorCode)  {}
func (b *bufStream) SetReadDeadline(_ time.Time) error  { return nil }
func (b *bufStream) Close() error                       { return nil }
func (b *bufStream) CancelWrite(_ quic.StreamErrorCode) {}
func (b *bufStream) Context() context.Context           { return context.Background() }
func (b *bufStream) SetWriteDeadline(_ time.Time) error { return nil }
func (b *bufStream) SetDeadline(_ time.Time) error      { return nil }

// HandleProviderHTTP is the HTTP-path mount for /provider/* — paths that
// historically only served on the QUIC orchestrator stream. We feed the request through the shared dispatcher
// using a bufStream adapter and replay the captured raw HTTP/1.1 response
// onto the real ResponseWriter. Keeps a single source of truth for the
// routing switch in stream.go.
func (p *Provider) HandleProviderHTTP(w http.ResponseWriter, r *http.Request) {
	bs := &bufStream{Buffer: new(bytes.Buffer)}
	p.dispatchOrchestratorRequest(bs, r)
	// Parse the raw HTTP response captured in the buffer.
	resp, err := http.ReadResponse(bufio.NewReader(bs.Buffer), r)
	if err != nil {
		// Empty response (handler returned without writing) — treat as 502.
		http.Error(w, "provider dispatch: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vv := range resp.Header {
		w.Header()[k] = vv
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// routeServiceJobsPath intercepts provider-level paths under /svc/{name}/
// and dispatches them to the JobsHandler with service= query injected.
// Returns true when the request was handled (caller must stop) and false
// when the path is not provider-level and the caller should continue to
// the engine reverse-proxy. Mirrors the QUIC stream dispatcher's logic
// in stream.go:1817 so the same URL shape works on both transports.
func (p *Provider) routeServiceJobsPath(w http.ResponseWriter, r *http.Request, svcName, rest string) bool {
	switch r.Method {
	case http.MethodGet, http.MethodDelete, http.MethodPost:
	default:
		return false
	}

	injectService := func() {
		q := r.URL.Query()
		q.Set("service", svcName)
		r.URL.RawQuery = q.Encode()
	}

	switch {
	case r.Method == http.MethodGet && rest == "/run-schema":
		// M1: serve the service's api.run schema so the CLI can build its
		// --flags dynamically. The target node serves its own (engine/version
		// may differ — remote is the source of truth for cross-node).
		q := r.URL.Query()
		p.handleRunSchema(w, svcName, q.Get("path"), q.Get("variants") == "1")
		return true
	case r.Method == http.MethodPost && rest == "/v1/jobs":
		// Submit. Inject service so callers that put the name in the URL
		// (rather than in the JSON body) still resolve the right queue.
		r.URL.Path = "/v1/jobs"
		p.jobsHandler.handleSubmitForService(w, r, svcName)
		return true
	case r.Method == http.MethodGet && (rest == "/v1/queue/stats" || rest == "/v1/jobs" || rest == "/v1/jobs/"):
		injectService()
		r.URL.Path = "/v1/queue/stats"
		p.jobsHandler.handleStats(w, r)
		return true
	case strings.HasPrefix(rest, "/v1/jobs/"):
		r.URL.Path = rest
		p.jobsHandler.handleByID(w, r)
		return true
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "/outputs/"):
		r.URL.Path = rest
		p.jobsHandler.handleOutputs(w, r)
		return true
	}
	return false
}

// pictureRule reports whether a service makes pictures, and the model
// architecture behind it (the engine .env ARCH), for the size check.
func (p *Provider) pictureRule(svcName string) (string, bool) {
	if p.pictureRuleFor != nil {
		return p.pictureRuleFor(svcName)
	}
	if !isPictureService(p.apiSpecFor(svcName)) {
		return "", false
	}
	svc, _ := p.findService(svcName)
	return engineArch(svc), true
}

// apiSpecFor resolves a service's manifest api block, or nil when the service
// has no manifest. Injected into JobsHandler so submit-time param mapping can
// find the run template(s), the path allowlist, and any wire encoding.
func (p *Provider) apiSpecFor(svcName string) *manifest.APISpec {
	svc, ok := p.findService(svcName)
	if !ok {
		return nil
	}
	m := loadServiceManifest(svc, p.PackagesDir)
	if m == nil {
		return nil
	}
	return &m.API
}

// engineDown reports whether the named service's engine can't currently serve
// inference, so a submission fails fast (503) instead of queuing a job that
// can only fail at dispatch. Two-tier so a stopped engine ALWAYS rejects:
//
//   - if the watcher already saw it "ready"/"starting" → trust that (no I/O)
//   - otherwise (stopped/stopping, OR never observed because the provider
//     started while it was down) → probe the manifest ready_check once
//
// The probe is a plain HTTP GET — it never runs a wsl/docker command, so a
// stopped WSL/engine is not woken (a dead port just refuses instantly).
// docs/TODO/isann-cli-phase3.md.
func (p *Provider) engineDown(svcName string) bool {
	p.svcStateMu.Lock()
	st, seen := p.svcStates[svcName]
	p.svcStateMu.Unlock()
	if seen && (st.phase == "ready" || st.phase == "starting") {
		return false
	}
	// stopped / stopping / never-seen → confirm by probing the engine.
	return !p.engineReachable(svcName)
}

// engineReachable probes a service's manifest ready_check endpoint once
// (HTTP GET, short timeout) and reports whether it answered 200. HTTP only —
// no wsl/docker call — so it never wakes a stopped engine/WSL. Returns true
// when there is nothing to probe (unknown service / no ready_check) so we
// never block submissions on uncertainty.
func (p *Provider) engineReachable(svcName string) bool {
	svc, ok := p.findService(svcName)
	if !ok {
		return true
	}
	m := loadServiceManifest(svc, p.PackagesDir)
	if m == nil || m.ReadyCheck.URL == "" {
		return true
	}
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(resolveAddrTemplate(m.ReadyCheck.URL, svc.Addr))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// runSchemaSet is the ?variants=1 response: the default run plus every run
// variant, so the CLI can build a union of --flags and pick a variant (e.g.
// sd's /v1/images/edits img2img) by which params the user supplied.
type runSchemaSet struct {
	Default  *manifest.RunSpec  `json:"default"`
	Variants []manifest.RunSpec `json:"variants"`
}

// handleRunSchema serves GET /svc/<name>/run-schema — the service's run spec
// (path/method/params/result) the CLI reads to build its --flags dynamically
// (M1). Query forms:
//   - (none)         → the default run
//   - ?path=<p>      → the run variant matching engine path p (e.g. img2img)
//   - ?variants=1    → { default, variants[] } for union-of-flags + selection
//
// 404 when the service is unknown or has no matching run spec.
func (p *Provider) handleRunSchema(w http.ResponseWriter, svcName, path string, variants bool) {
	api := p.apiSpecFor(svcName)
	if api == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "no api.run schema for service: " + svcName})
		return
	}
	if variants {
		writeJSON(w, http.StatusOK, runSchemaSet{Default: api.Run, Variants: api.Runs})
		return
	}
	rs := api.RunFor(path)
	if rs == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "no api.run schema for service: " + svcName})
		return
	}
	writeJSON(w, http.StatusOK, rs)
}

// HandleServiceProxy reverse-proxies /svc/{serviceName}/{rest} to the
// service's backend address (provider.json's services[name].addr — the
// engine's listening port, e.g. localhost:17860 for sd, localhost:7862
// for llama). Replaces the legacy QUIC HTTPService stream path.
//
// Provider-level endpoints (queue, jobs, outputs) are intercepted before
// the reverse-proxy: /v1/jobs[/...], /v1/queue/stats, /outputs/... resolve
// against the per-service JobsHandler rather than the engine binary, since
// sd-server / llama-server / vllm don't implement those paths — IANN's
// queue is the source of truth. Mirrors the dispatch in stream.go:1817.
func (p *Provider) HandleServiceProxy(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/svc/")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		http.Error(w, "invalid /svc/{name}/... path", http.StatusBadRequest)
		return
	}
	svcName := parts[0]
	rest := "/"
	if len(parts) == 2 && parts[1] != "" {
		rest = "/" + parts[1]
	}

	// Provider-level paths handled by JobsHandler — engine never sees them.
	// service= query is injected so handleStats / handleSubmit pick the
	// right per-service queue without the caller spelling it out twice.
	if p.jobsHandler != nil && svcName != "terminal" {
		if p.routeServiceJobsPath(w, r, svcName, rest) {
			return
		}
	}

	p.CfgMu.RLock()
	var addr string
	for _, s := range p.Cfg.Services {
		if s.Name == svcName {
			addr = s.Addr
			break
		}
	}
	p.CfgMu.RUnlock()
	if addr == "" {
		http.Error(w, "service not found: "+svcName, http.StatusNotFound)
		return
	}
	// A picture the engine cannot make is refused before it reaches the
	// engine (image_size.go): a free node's direct call has no gate in front.
	if r.Method == http.MethodPost {
		if arch, picture := p.pictureRule(svcName); picture {
			body, err := readRequestBody(w, r)
			if err != nil {
				if isBodyTooLarge(err) {
					http.Error(w, bodyTooLargeMessage, http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
				return
			}
			if err := checkPictureRequest(r.Header.Get("Content-Type"), body, arch); err != nil {
				refusePicture(w, err)
				return
			}
			// images / images[] (or image mixed with image[]) → image[], the
			// one name sd.cpp reads several pictures under (picture_parts.go).
			if fixed, changed := normalizePictureParts(r.Header.Get("Content-Type"), body); changed {
				body = fixed
				r.ContentLength = int64(len(body))
				r.Header.Del("Content-Length")
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
	}

	targetURL := "http://" + addr + rest
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	// ?timeout=<sec> bounds the whole engine call (the same convention and the same
	// 1-600 s clamp as the job path, see clampTimeoutSecs). The query is also passed on
	// to the engine as before. Without it there is no limit: an image or a long answer
	// may take minutes, so no default is imposed here.
	ctx := r.Context()
	limit := clampTimeoutSecs(r.URL.Query().Get("timeout"))
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(limit)*time.Second)
		defer cancel()
	}
	proxyReq, err := http.NewRequestWithContext(ctx, r.Method, targetURL, r.Body)
	if err != nil {
		http.Error(w, "svc proxy request: "+err.Error(), http.StatusInternalServerError)
		return
	}
	for k, vv := range r.Header {
		if !queue.EngineHeader(k) { // no caller credentials to the engine (SEC-17)
			continue
		}
		for _, v := range vv {
			proxyReq.Header.Add(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(proxyReq)
	if err != nil {
		// The caller's own limit ran out before the engine answered: a 504 that says
		// so, not the 502 of an engine that cannot be reached.
		if limit > 0 && r.Context().Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGatewayTimeout)
			fmt.Fprintf(w, `{"error":"svc proxy: no answer within %d seconds (the ?timeout= limit)"}`, limit)
			return
		}
		http.Error(w, `{"error":"svc proxy: `+err.Error()+`"}`, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
}
