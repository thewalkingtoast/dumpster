// Package app wires listeners, storage and the web UI together.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/thewalkingtoast/dumpster/internal/hub"
	"github.com/thewalkingtoast/dumpster/internal/id"
	"github.com/thewalkingtoast/dumpster/internal/ratelimit"
	"github.com/thewalkingtoast/dumpster/internal/redisstore"
	"github.com/thewalkingtoast/dumpster/internal/store"
)

// Addrs are the addresses the listeners actually bound to.
type Addrs struct {
	HTTP string
	GRPC string
	TCP  string
	UDP  string
}

// App owns every listener and the state behind them.
type App struct {
	cfg    Config
	store  store.Backend
	hub    *hub.Hub
	rl     *ratelimit.Limiter
	ingest *ratelimit.Limiter

	// snapshotter is non-nil when DUMP_MEMORY_TO_STORE_ON_STOP is on: mem stays
	// the primary store and snapshotter saves/restores it through Redis.
	snapshotter *redisstore.Snapshotter
	mem         *store.Store
	snapOnce    sync.Once

	// sseKeepAlive is how often an idle listener gets a comment line. Proxies cut
	// silent streams (nginx proxy_read_timeout, Cloudflare 100s, many middleboxes
	// sooner), and a debug page whose stream quietly dies is worse than useless.
	sseKeepAlive time.Duration

	// bodyReadTimeout bounds how long an HTTP ingest or rent-form body may take
	// to arrive. Overridable in tests.
	bodyReadTimeout time.Duration

	// welcomeEvery is the gap between the automatic events a new listener gets and
	// the automatic pings a new socket gets. One a second, not all at once: the
	// point is to watch them arrive, and a burst that lands in one frame proves the
	// pipe opens but not that it stays open.
	welcomeEvery time.Duration
	conns        *connGate
	csrf         *csrf
	log          *slog.Logger

	httpSrv *http.Server
	httpLis net.Listener
	grpcSrv *grpc.Server
	grpcLis net.Listener
	tcpLis  net.Listener
	udpConn net.PacketConn

	mu      sync.Mutex
	addrs   Addrs
	baseURL string

	ctx    context.Context
	cancel context.CancelFunc

	// initErr is a construction-time configuration error, surfaced by Start so a
	// bad flag exits cleanly rather than panicking inside New.
	initErr error
}

// New builds an App. Nothing is bound until Start.
func New(cfg Config) *App {
	ctx, cancel := context.WithCancel(context.Background())
	tokens, err := newCSRF([]byte(cfg.CSRFSecret))
	// A bad secret is a configuration mistake, not a crash: carry it to Start so
	// the process exits with a message instead of a stack trace.
	var initErr error
	if err != nil {
		initErr = fmt.Errorf("csrf secret: %w", err)
	}
	return &App{
		initErr: initErr,
		cfg:     cfg,
		hub:     hub.New(128),
		rl:      ratelimit.New(cfg.RentPerHour, time.Hour),
		ingest:  ratelimit.New(cfg.IngestPerMinute, time.Minute),

		sseKeepAlive:    15 * time.Second,
		bodyReadTimeout: 30 * time.Second,
		welcomeEvery:    time.Second,
		conns:           newConnGate(cfg.MaxConnsPerIP),
		csrf:            tokens,
		log:             slog.Default(),
		ctx:             ctx,
		cancel:          cancel,
	}
}

// Start binds the HTTP listener and serves it. It returns once the port is
// bound, so callers can read Addrs immediately.
func (a *App) Start() error {
	if a.initErr != nil {
		return a.initErr
	}
	db, err := a.openStore()
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	a.store = db

	hl, err := net.Listen("tcp", a.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen http: %w", err)
	}
	a.httpLis = hl

	gl, err := net.Listen("tcp", a.cfg.GRPCAddr)
	if err != nil {
		_ = hl.Close()
		return fmt.Errorf("listen grpc: %w", err)
	}
	a.grpcLis = gl
	creds, err := a.grpcTransportCreds()
	if err != nil {
		_ = hl.Close()
		_ = gl.Close()
		return err
	}
	a.grpcSrv = a.newGRPCServer(creds)

	tl, err := net.Listen("tcp", a.cfg.TCPAddr)
	if err != nil {
		_ = hl.Close()
		_ = gl.Close()
		return fmt.Errorf("listen tcp: %w", err)
	}
	a.tcpLis = tl

	ul, err := net.ListenPacket("udp", a.cfg.UDPAddr)
	if err != nil {
		_ = hl.Close()
		_ = gl.Close()
		_ = tl.Close()
		return fmt.Errorf("listen udp: %w", err)
	}
	a.udpConn = ul

	base := strings.TrimRight(a.cfg.BaseURL, "/")
	if base == "" {
		base = "http://" + hl.Addr().String()
	}
	a.mu.Lock()
	a.addrs = Addrs{
		HTTP: hl.Addr().String(),
		GRPC: gl.Addr().String(),
		TCP:  tl.Addr().String(),
		UDP:  ul.LocalAddr().String(),
	}
	a.baseURL = base
	a.mu.Unlock()

	a.httpSrv = &http.Server{
		Handler:           a.withHeaders(a.routes()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       75 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ConnContext:       withConnAcceptedAt,
		ErrorLog:          log.New(io.Discard, "", 0),
	}

	go func() { _ = a.httpSrv.Serve(hl) }()
	go func() { _ = a.grpcSrv.Serve(gatedListener{Listener: gl, app: a}) }()
	go a.acceptTCP(tl)
	go a.readUDP(ul)
	go a.reapLoop()

	if a.cfg.RedisURL != "" && !a.cfg.MemoryToStoreOnStop {
		self := a.cfg.InstanceID
		if self == "" {
			self, _ = id.New()
		}
		broker, err := hub.NewRedisBroker(a.ctx, a.cfg.RedisURL, "dumpster:", self)
		if err != nil {
			return fmt.Errorf("start pubsub relay: %w", err)
		}
		a.hub.UseBroker(broker)
		go func() { _ = a.hub.RunBroker(a.ctx) }()
	}
	return nil
}

// Shutdown stops accepting, drains the HTTP server, and ends the reaper.
// Shutdown drains in the order that keeps the ctx budget useful.
//
// A memory snapshot (when enabled) is written first, before anything can block:
// the signal trap's one durable job must not be starved by a lingering stream.
//
// HTTP goes first because it is the only listener whose handlers can be
// mid-request, and it is the only one that honours the deadline. Keep-alives are
// disabled first so idle connections are closed rather than held open.
//
// gRPC goes second, and is bounded explicitly: GracefulStop has no deadline of
// its own, so a stuck stream would otherwise hang the shutdown forever. If the
// budget runs out we fall back to a hard Stop.
//
// The remaining listeners are closed last, after which the app context is
// cancelled to retire the reaper and any pub/sub relay.
func (a *App) Shutdown(ctx context.Context) error {
	var firstErr error
	// Snapshot before draining: an open SSE stream can consume the whole ctx
	// budget in http.Server.Shutdown, and the one thing a container stop must
	// not skip is serializing the yard. Saving while listeners are still open is
	// safe — Export takes each entry's lock — and snapOnce keeps a second
	// Shutdown (after the store is empty) from overwriting the snapshot.
	if a.snapshotter != nil {
		a.snapOnce.Do(func() {
			if err := a.saveMemorySnapshot(ctx); err != nil {
				firstErr = err
			}
			if err := a.snapshotter.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		})
	}
	if a.httpSrv != nil {
		a.httpSrv.SetKeepAlivesEnabled(false)
		if err := a.httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, context.Canceled) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if a.grpcSrv != nil {
		stopped := make(chan struct{})
		go func() {
			a.grpcSrv.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-ctx.Done():
			a.grpcSrv.Stop()
			<-stopped
		}
	}
	if a.tcpLis != nil {
		_ = a.tcpLis.Close()
	}
	if a.udpConn != nil {
		_ = a.udpConn.Close()
	}
	if a.store != nil {
		_ = a.store.Shutdown()
	}
	a.cancel()
	return firstErr
}

// saveMemorySnapshot serializes every live dumpster to Redis before the store
// is dropped, so the snapshot is the last state the process saw.
func (a *App) saveMemorySnapshot(ctx context.Context) error {
	if a.mem == nil {
		return nil
	}
	snaps := a.mem.Export()
	if err := a.snapshotter.Save(ctx, snaps); err != nil {
		return fmt.Errorf("save memory snapshot: %w", err)
	}
	a.log.Info("memory snapshot saved", "dumpsters", len(snaps))
	return nil
}

// Addrs returns the bound addresses.
func (a *App) Addrs() Addrs {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.addrs
}

// BaseURL is the origin used for links and for the command hints.
func (a *App) BaseURL() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.baseURL
}

// Log exposes the app logger to handlers.
func (a *App) Log() *slog.Logger { return a.log }

// openStore picks the backend. Redis is opt-in, so the default build needs no
// external service at all.
func (a *App) openStore() (store.Backend, error) {
	if a.cfg.MemoryToStoreOnStop {
		if a.cfg.RedisURL == "" {
			return nil, errors.New("DUMP_MEMORY_TO_STORE_ON_STOP requires DUMPSTER_REDIS_URL")
		}
		snap, err := redisstore.NewSnapshotter(a.ctx, redisstore.SnapshotOptions{URL: a.cfg.RedisURL})
		if err != nil {
			return nil, fmt.Errorf("open memory snapshot: %w", err)
		}
		mem := a.newMemoryStore()
		snaps, err := snap.Load(a.ctx)
		if err != nil {
			_ = snap.Close()
			return nil, fmt.Errorf("restore memory snapshot: %w", err)
		}
		restored := mem.Restore(snaps)
		a.mem = mem
		a.snapshotter = snap
		a.log.Info("memory snapshot restored", "dumpsters", restored)
		return mem, nil
	}
	if a.cfg.RedisURL == "" {
		return a.newMemoryStore(), nil
	}
	// The byte ceilings are enforced by the in-memory store. Redis keeps records
	// out of this process, so its own maxmemory policy is the equivalent control.
	if a.cfg.MaxBytes > 0 || a.cfg.MaxBytesPerDumpster > 0 {
		a.log.Warn("byte budgets not applied to the redis backend; use redis maxmemory",
			"max_bytes", a.cfg.MaxBytes, "max_bytes_per_dumpster", a.cfg.MaxBytesPerDumpster)
	}
	return redisstore.New(a.ctx, redisstore.Options{
		URL:          a.cfg.RedisURL,
		TTL:          a.cfg.TTL,
		MaxRecords:   a.cfg.MaxRecords,
		MaxEvents:    a.cfg.MaxEvents,
		MaxDumpsters: a.cfg.MaxDumpsters,
		MaxPerIP:     a.cfg.MaxPerIP,
	})
}

// newMemoryStore builds the in-process store from the configured limits.
func (a *App) newMemoryStore() *store.Store {
	return store.New(store.Limits{
		MaxRecords:   a.cfg.MaxRecords,
		MaxEvents:    a.cfg.MaxEvents,
		MaxDumpsters: a.cfg.MaxDumpsters,
		MaxPerIP:     a.cfg.MaxPerIP,

		MaxBytesPerDumpster: a.cfg.MaxBytesPerDumpster,
		MaxBytes:            a.cfg.MaxBytes,
	}, a.cfg.TTL)
}
