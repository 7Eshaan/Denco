// Package engine runs many torrents at once. It owns everything the daemon
// shares between torrents: the peer port (one torrent.Listener), our peer
// ID, the resume store, and the download queue. Each started torrent gets a
// goroutine that opens its storage, checks its saved progress, and runs a
// torrent.Session with a resume.Saver until it is paused, removed, fails,
// or the engine closes.
//
// Files:
//
//	engine.go   – Engine, Open/Close, scheduling and the per-torrent run goroutine
//	queue.go    – the download queue: order, moves, force start (D58)
//	commands.go – Add, Pause, Resume, ForceStart, Remove and torrent lookup
//	view.go     – read-only views (Torrent, File, Peer, Overview) for the UI
//	magnet.go   – magnet links: AddMagnet and fetching metadata before the first run
//
// Concurrency: one mutex guards the torrent table and every entry's fields.
// Methods may be called from any goroutine (the IPC server calls them
// concurrently). Nothing slow (disk checks, network) runs under the mutex
// except small resume-file writes. See DECISIONS D29.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/7Eshaan/Denco/internal/bitfield"
	"github.com/7Eshaan/Denco/internal/dht"
	"github.com/7Eshaan/Denco/internal/metadata"
	"github.com/7Eshaan/Denco/internal/metainfo"
	"github.com/7Eshaan/Denco/internal/peer"
	"github.com/7Eshaan/Denco/internal/peerid"
	"github.com/7Eshaan/Denco/internal/pieces"
	"github.com/7Eshaan/Denco/internal/portmap"
	"github.com/7Eshaan/Denco/internal/ratelimit"
	"github.com/7Eshaan/Denco/internal/resume"
	"github.com/7Eshaan/Denco/internal/storage"
	"github.com/7Eshaan/Denco/internal/torrent"
	"github.com/7Eshaan/Denco/internal/tracker"
	"github.com/7Eshaan/Denco/internal/udpmux"
	"github.com/7Eshaan/Denco/internal/utp"
	"github.com/7Eshaan/Denco/internal/webseed"
)

// Config configures an Engine. StateDir and DownloadDir are required.
type Config struct {
	StateDir    string // resume store directory
	DownloadDir string // default download directory for Add
	ListenAddr  string // peer port, e.g. ":6881" (default); falls back to a random port if busy
	MaxActive   int    // torrents downloading at once; seeding ones don't count; default 5
	SaveEvery   time.Duration
	// Total speed limits in bytes/s for all torrents together; 0 = unlimited.
	// Changeable later with SetLimits.
	DownloadLimit, UploadLimit int64
	// EnableDHT runs a DHT node (UDP, on the peer port's number if free)
	// shared by all torrents; DHTBootstrap are its routers. Its state is
	// kept in StateDir/dht.json.
	EnableDHT bool
	// EnableIPv6 (D60): an IPv6 DHT node next to the IPv4 one (BEP 32),
	// announces to trackers over both families (BEP 7), and IPv6 peers.
	// Off: IPv4 only (incoming IPv6 connections are still accepted).
	// DHT6Addr overrides where the IPv6 node listens (tests); by default it
	// is the peer port's number on every IPv6 address, or nothing when
	// ListenAddr names an IPv4 address.
	EnableIPv6 bool
	DHT6Addr   string
	// WebSeedLocal lets web seeds be on this machine or the local network
	// (tests only: a torrent mustn't make the daemon contact local
	// services, D61).
	WebSeedLocal bool
	DHTBootstrap []string
	// Seeding limits (D45): a complete torrent stops seeding ("finished")
	// at this ratio or after this much seeding time; 0 = no limit. A
	// torrent's own seeding mode ("on"/"off") overrides them. Changeable
	// later with SetSeedLimits. SeedCheckEvery is how often they are
	// checked (default 5s; tests shrink it).
	SeedRatio      float64
	SeedTime       time.Duration
	SeedCheckEvery time.Duration
	// PortForward asks the router to forward the peer port (TCP) and the
	// DHT port (UDP) via NAT-PMP or UPnP (D49). PortMap holds discovery
	// overrides for tests; its Ports and Logger are set by the engine.
	PortForward bool
	PortMap     portmap.Config
	// RetryBase / RetryMax: a torrent that failed is retried after
	// RetryBase, doubling up to RetryMax (D47). Defaults 1 min and 1 h.
	RetryBase, RetryMax time.Duration
	// Session is the template for every torrent session (timeouts, peer
	// limits, announcer). PeerID, Port, Logger, NoSeed and the rate
	// limiters are set by the engine.
	Session torrent.Config
	Logger  *slog.Logger // default: discard
}

// Engine manages all torrents of one daemon.
type Engine struct {
	cfg     Config
	log     *slog.Logger
	store   *resume.Store
	ln      *torrent.Listener
	peerID  peerid.ID
	started time.Time
	down    *ratelimit.Limiter // shared by every connection
	up      *ratelimit.Limiter
	pacer   *torrent.Pacer // paces every session under the download limit (D46)
	dht     *dht.Dual      // nil when DHT is off
	// UDP (D64): one socket per family shared by the DHT and uTP (nil when
	// neither runs, or no IPv6), and the uTP dialer (nil: transport tcp).
	mux4, mux6 *udpmux.Mux
	utp        *utp.Dialer
	portmap    *portmap.Mapper // nil when port forwarding is off

	mu        sync.Mutex
	seedRatio float64       // current limits (Config values, then SetSeedLimits)
	seedTime  time.Duration //
	byID      map[int]*entry
	byHash    map[metainfo.Hash]*entry
	nextID    int
	closed    bool
	finished  struct{ up, down int64 } // payload moved by sessions that have ended

	wg        sync.WaitGroup // run goroutines
	closeOnce sync.Once
}

// entry is one torrent. All fields are guarded by Engine.mu. hash never
// changes; mi and layout are set once — at creation, or for a magnet link
// when its run goroutine receives the metadata — and never change after.
type entry struct {
	id     int
	hash   metainfo.Hash
	mi     *metainfo.MetaInfo // nil: magnet link without metadata yet
	layout *storage.Layout    // nil with mi

	state resume.State       // last persisted state (while running: as of start)
	have  *bitfield.Bitfield // pieces believed good while not running

	// Cached per-file skip flags and wanted-pieces bitfield (recomputed lazily
	// whenever state.Skip or mi changes).
	skipCached bool
	skipCache  []bool
	wantCache  *bitfield.Bitfield

	// The user's per-torrent choices; the entry owns them and every save
	// records them (flagsTo).
	paused        bool
	uploadsPaused bool   // choke every peer; downloading goes on
	seedMode      string // "" = global limits, SeedOn, SeedOff
	finished      bool   // stopped seeding (limit or mode off); not restarted on its own
	queue         int    // download-queue order key: smaller starts first (queue.go)
	forced        bool   // starts even when MaxActive downloads are running
	// The torrent's own speed limits (D59). Never nil (rate 0 = none); they
	// outlive its runs, so a change applies at once to a running session.
	downLim, upLim *ratelimit.Limiter

	removing bool  // Remove is waiting for the run goroutine
	err      error // why it last stopped; cleared by Resume or a retry

	// Automatic retry (retry.go): failures in a row, when the next try is
	// due, and its timer.
	retries    int
	retryAt    time.Time
	retryTimer *time.Timer

	// Set while the run goroutine is alive.
	running  bool
	checking bool // opening storage / checking saved data
	cancel   context.CancelFunc
	done     chan struct{} // closed when the run goroutine has exited
	sess     *torrent.Session
	saver    *resume.Saver          // set with sess
	snapshot func() resume.Snapshot // set with sess: what saves record
	seeded   atomic.Int64           // ns spent seeding during this run
	fetcher  *metadata.Fetcher      // set while fetching a magnet's metadata
	// bootstrap: peers the metadata fetcher found, handed to the first
	// session (a magnet's x.pe peers are known nowhere else).
	bootstrap []netip.AddrPort
}

// ErrClosed is returned by methods called after Close.
var ErrClosed = errors.New("engine: closed")

// Open starts an engine: it opens the resume store and the peer port, loads
// every saved torrent, and starts those that aren't paused (up to MaxActive
// downloading).
func Open(cfg Config) (*Engine, error) {
	if cfg.StateDir == "" || cfg.DownloadDir == "" {
		return nil, errors.New("engine: StateDir and DownloadDir are required")
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":6881"
	}
	if cfg.MaxActive <= 0 {
		cfg.MaxActive = 5
	}
	if cfg.SaveEvery <= 0 {
		cfg.SaveEvery = 30 * time.Second
	}
	if cfg.SeedCheckEvery <= 0 {
		cfg.SeedCheckEvery = 5 * time.Second
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = time.Minute
	}
	if cfg.RetryMax <= 0 {
		cfg.RetryMax = time.Hour
	}
	if cfg.Session.Announcer == nil {
		// Sessions and magnet fetches announce over both families (BEP 7).
		cfg.Session.Announcer = &tracker.Client{DualStack: cfg.EnableIPv6}
	}
	if cfg.Session.MaxPeers <= 0 {
		cfg.Session.MaxPeers = 50 // same default as torrent.Config; set here so Overview can show it
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	store, err := resume.OpenStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	id := cfg.Session.PeerID
	if id == (peerid.ID{}) {
		id = peerid.New()
	}
	down, up := ratelimit.New(cfg.DownloadLimit), ratelimit.New(cfg.UploadLimit)
	ln, err := listen(cfg.ListenAddr, peer.Options{PeerID: id, ReadLimiter: down, Extensions: true, DHT: cfg.EnableDHT,
		Encryption: cfg.Session.PeerOpts.Encryption}, log)
	if err != nil {
		return nil, fmt.Errorf("engine: peer port: %w", err)
	}
	e := &Engine{
		cfg: cfg, log: log, store: store, ln: ln, peerID: id, started: time.Now(), down: down, up: up,
		pacer: torrent.NewPacer(down),
		byID:  map[int]*entry{}, byHash: map[metainfo.Hash]*entry{}, nextID: 1,
		seedRatio: cfg.SeedRatio, seedTime: cfg.SeedTime,
	}
	transport := cfg.Session.PeerOpts.Transport
	if cfg.EnableDHT || transport != peer.TransportTCP {
		if e.mux4, e.mux6, err = openUDP(cfg, ln.Port(), log); err != nil {
			ln.Close()
			return nil, err
		}
	}
	if cfg.EnableDHT {
		if e.dht, err = openDHT(cfg, e.mux4, e.mux6, log); err != nil {
			e.closeShared()
			return nil, err
		}
	}
	if transport != peer.TransportTCP {
		e.startUTP()
	}
	if transport == peer.TransportUTP {
		ln.RefuseTCP()
	}
	if cfg.PortForward {
		e.startPortMap()
	}
	if err := e.load(); err != nil {
		e.closeShared()
		return nil, err
	}
	e.mu.Lock()
	e.scheduleLocked()
	e.mu.Unlock()
	return e, nil
}

// startPortMap asks the router to forward our peer and DHT ports.
func (e *Engine) startPortMap() {
	pc := e.cfg.PortMap
	pc.Ports = []portmap.Port{{Proto: portmap.TCP, Internal: e.ln.Port()}}
	if e.mux4 != nil { // the DHT and uTP (D64)
		pc.Ports = append(pc.Ports, portmap.Port{Proto: portmap.UDP, Internal: e.mux4.Port()})
	}
	pc.Logger = e.log
	e.portmap = portmap.Start(pc)
}

// publicPort is the TCP port the router forwards to our peer port, or 0
// if it doesn't (then the peer port itself is announced).
func (e *Engine) publicPort() uint16 {
	if e.portmap == nil {
		return 0
	}
	ext, _ := e.portmap.External(portmap.TCP, e.ln.Port())
	return ext
}

// listen opens the peer port, falling back to a random one if it's taken
// (e.g. another client is running).
func listen(addr string, opts peer.Options, log *slog.Logger) (*torrent.Listener, error) {
	ln, err := torrent.Listen(addr, opts, log)
	host, port, serr := net.SplitHostPort(addr)
	if err == nil || serr != nil || port == "0" {
		return ln, err
	}
	log.Warn("peer port unavailable; using a random port", "addr", addr, "err", err)
	return torrent.Listen(net.JoinHostPort(host, "0"), opts, log)
}

// openUDP opens the UDP sockets the DHT and uTP share (D64): IPv4 on
// port `port` (the peer port's number, as most clients do; a random one
// if that's taken) and, with EnableIPv6, IPv6 on the same number (D60).
// No IPv6 on this machine just means no IPv6 socket.
func openUDP(cfg Config, port uint16, log *slog.Logger) (v4, v6 *udpmux.Mux, err error) {
	host, _, _ := net.SplitHostPort(cfg.ListenAddr)
	open := func(network, addr string) (*udpmux.Mux, error) {
		m, err := udpmux.Listen(network, addr)
		if err != nil {
			h, _, _ := net.SplitHostPort(addr)
			log.Warn("UDP port unavailable; using a random port", "addr", addr, "err", err)
			m, err = udpmux.Listen(network, net.JoinHostPort(h, "0"))
		}
		return m, err
	}
	if v4, err = open("udp4", net.JoinHostPort(host, strconv.Itoa(int(port)))); err != nil {
		return nil, nil, fmt.Errorf("engine: UDP port: %w", err)
	}
	if !cfg.EnableIPv6 {
		return v4, nil, nil
	}
	addr6 := cfg.DHT6Addr
	if addr6 == "" {
		ip, err := netip.ParseAddr(host)
		switch {
		case host == "":
			addr6 = net.JoinHostPort("::", strconv.Itoa(int(v4.Port())))
		case err == nil && ip.Is6():
			addr6 = net.JoinHostPort(host, strconv.Itoa(int(v4.Port())))
		default:
			return v4, nil, nil // bound to an IPv4 address (or a name): IPv4 only
		}
	}
	if v6, err = open("udp6", addr6); err != nil {
		log.Info("no IPv6 UDP socket (this machine may have no IPv6)", "err", err)
		v6 = nil
	}
	return v4, v6, nil
}

// openDHT starts the DHT on the shared UDP sockets: an IPv4 node and, if
// there is an IPv6 socket, an IPv6 node (BEP 32, D60).
func openDHT(cfg Config, v4, v6 *udpmux.Mux, log *slog.Logger) (*dht.Dual, error) {
	base := dht.Config{Bootstrap: cfg.DHTBootstrap, Logger: log}
	v4cfg := base
	v4cfg.StateFile = filepath.Join(cfg.StateDir, "dht.json")
	v4cfg.Conn = v4.Endpoint(udpmux.IsDHT, 1024)
	n4, err := dht.Open(v4cfg)
	if err != nil {
		return nil, fmt.Errorf("engine: %w", err)
	}
	d := &dht.Dual{V4: n4}
	if v6 == nil {
		return d, nil
	}
	v6cfg := base
	v6cfg.IPv6 = true
	v6cfg.StateFile = filepath.Join(cfg.StateDir, "dht6.json")
	v6cfg.Conn = v6.Endpoint(udpmux.IsDHT, 1024)
	if d.V6, err = dht.Open(v6cfg); err != nil {
		log.Info("no IPv6 DHT node", "err", err)
		d.V6 = nil
	}
	return d, nil
}

// startUTP runs uTP on the shared UDP sockets (D64): incoming uTP peers
// reach the Listener, and sessions dial over e.utp.
func (e *Engine) startUTP() {
	var d utp.Dialer
	for _, m := range []*udpmux.Mux{e.mux4, e.mux6} {
		if m == nil {
			continue
		}
		s := utp.NewSocket(m.Endpoint(udpmux.IsUTP, 4096), utp.Config{})
		e.ln.Serve(s)
		if m == e.mux4 {
			d.V4 = s
		} else {
			d.V6 = s
		}
	}
	e.utp = &d
}

// closeShared closes what all torrents share, once none is running.
func (e *Engine) closeShared() {
	if e.portmap != nil {
		e.portmap.Close() // removes the router's mappings
	}
	if e.dht != nil {
		e.dht.Close() // saves its routing table for the next start
	}
	e.ln.Close() // with the uTP sockets
	for _, m := range []*udpmux.Mux{e.mux4, e.mux6} {
		if m != nil {
			m.Close()
		}
	}
}

// load restores every torrent in the resume store. Broken entries are
// logged and skipped (their files are left alone).
func (e *Engine) load() error {
	list, err := e.store.List()
	if err != nil {
		return err
	}
	var needID []*entry
	for _, en := range list {
		if en.Err != nil {
			e.log.Warn("skipping unreadable resume entry", "err", en.Err)
			continue
		}
		t, err := e.restoreEntry(en)
		if err != nil {
			e.log.Warn("skipping saved torrent", "name", en.State.Name, "err", err)
			continue
		}
		e.byHash[t.hash] = t
		if id := en.State.ID; id > 0 && e.byID[id] == nil {
			t.id = id
			e.byID[id] = t
			e.nextID = max(e.nextID, id+1)
		} else {
			needID = append(needID, t) // e.g. saved by `denco download`
		}
	}
	// List is oldest first, so new IDs follow the order torrents were added.
	for _, t := range needID {
		t.id = e.nextID
		e.nextID++
		e.byID[t.id] = t
		t.state.ID = t.id
		if err := e.store.Save(&t.state, t.raw()); err != nil {
			e.log.Warn("saving torrent ID", "name", t.state.Name, "err", err)
		}
	}
	e.assignQueueLocked()
	return nil
}

// restoreEntry rebuilds a torrent from its saved state (and .torrent, if
// it has metadata).
func (e *Engine) restoreEntry(en resume.Entry) (*entry, error) {
	st := en.State
	t := &entry{state: *st, paused: st.Paused, uploadsPaused: st.UploadsPaused, seedMode: st.Seed, finished: st.Finished,
		queue: max(st.Queue, 0), forced: st.Forced,
		downLim: ratelimit.New(max(st.DownLimit, 0)), upLim: ratelimit.New(max(st.UpLimit, 0))}
	if en.Meta == nil { // magnet link still waiting for metadata
		h, err := hashFromHex(en.State.InfoHash)
		t.hash = h
		return t, err
	}
	layout, err := storage.NewLayout(en.State.DownloadDir, &en.Meta.Info)
	if err != nil {
		return nil, err
	}
	t.hash, t.mi, t.layout = en.Meta.InfoHash, en.Meta, layout
	t.have = savedHave(&t.state, &en.Meta.Info)
	return t, nil
}

// peerOpts are the connection options for sessions, the listener and
// metadata fetchers.
func (e *Engine) peerOpts() peer.Options {
	o := e.cfg.Session.PeerOpts
	o.PeerID, o.Extensions, o.ReadLimiter, o.DHT = e.peerID, true, e.down, e.dht != nil
	if e.utp != nil { // only when set: a nil *utp.Dialer in the interface isn't nil
		o.UTP = e.utp
	} else {
		o.Transport = peer.TransportTCP
	}
	return o
}

// savedHave decodes a state's bitfield; a broken one counts as nothing.
func savedHave(st *resume.State, info *metainfo.Info) *bitfield.Bitfield {
	if b, err := bitfield.FromBytes(st.Have, info.NumPieces()); err == nil {
		return b
	}
	return bitfield.New(info.NumPieces())
}

// Close stops every torrent (each makes a final clean save, so they resume
// on the next start), then closes the peer port. Safe to call twice.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		for _, t := range e.byID {
			t.stopRetryLocked(false)
			if t.running {
				t.cancel()
			}
		}
		e.mu.Unlock()
		e.wg.Wait()
		e.closeShared()
	})
	return nil
}

// SetLimits changes the total download and upload limits (bytes/s,
// 0 = unlimited) for every torrent, effective immediately.
func (e *Engine) SetLimits(down, up int64) {
	e.down.SetRate(down)
	e.up.SetRate(up)
	e.log.Info("speed limits changed", "download", down, "upload", up)
}

// --- queue ------------------------------------------------------------------------------

// scheduleLocked starts every torrent that should be running: all
// unpaused complete ones (seeding), forced ones, and other incomplete ones
// up to MaxActive, in queue order (D58). Called whenever something
// changes. Caller holds e.mu.
func (e *Engine) scheduleLocked() {
	if e.closed {
		return
	}
	active := 0
	for _, t := range e.byID {
		if t.running && !t.forced && !t.completeLocked() {
			active++
		}
	}
	for _, t := range e.queueOrderLocked() {
		if t.running || t.paused || t.removing || t.err != nil {
			continue
		}
		complete := t.completeLocked()
		if t.finished && !complete { // its selection grew: download again
			t.finished = false
			e.persistLocked(t)
		}
		if t.finished {
			continue
		}
		if complete {
			// Done seeding already (limit reached, mode off)? Then don't
			// start it just to stop it.
			if reason := e.seedStopLocked(t); reason != "" {
				t.finished = true
				e.persistLocked(t)
				e.log.Info("not seeding", "id", t.id, "torrent", t.name(), "reason", reason)
				continue
			}
		}
		if !complete && !t.forced {
			if active >= e.cfg.MaxActive {
				continue // stays queued
			}
			active++
		}
		e.startLocked(t)
	}
}

// completeLocked reports whether every piece is verified (or, before a
// check, was at the last save).
func (t *entry) completeLocked() bool {
	if t.sess != nil {
		select {
		case <-t.sess.Completed():
			return true
		default:
			return false
		}
	}
	return t.mi != nil && t.have.Covers(t.wantLocked())
}

func (t *entry) ensureSkipCacheLocked() {
	if t.skipCached {
		return
	}
	t.skipCached = true
	if t.mi == nil || len(t.state.Skip) == 0 {
		t.skipCache = nil
		t.wantCache = nil
		return
	}
	t.skipCache = pieces.SkipSet(t.state.Skip, len(t.mi.Info.Files))
	t.wantCache = pieces.Wanted(&t.mi.Info, t.skipCache)
}

func (t *entry) invalidateSkipCacheLocked() {
	t.skipCached = false
	t.skipCache = nil
	t.wantCache = nil
}

// skipLocked is the per-file skip flags (nil = every file wanted).
// Callers must treat the returned slice as read-only.
func (t *entry) skipLocked() []bool {
	if t.mi == nil || len(t.state.Skip) == 0 {
		return nil
	}
	t.ensureSkipCacheLocked()
	return t.skipCache
}

// wantLocked is the set of pieces of the wanted files (nil = all).
// Callers must treat the returned bitfield as read-only.
func (t *entry) wantLocked() *bitfield.Bitfield {
	if t.mi == nil || len(t.state.Skip) == 0 {
		return nil
	}
	t.ensureSkipCacheLocked()
	return t.wantCache
}

func (e *Engine) startLocked(t *entry) {
	ctx, cancel := context.WithCancel(context.Background())
	t.running, t.checking = true, true
	t.cancel = cancel
	t.done = make(chan struct{})
	t.err = nil
	t.seeded.Store(0)
	state := t.state // copy: the run goroutine works from this
	started := time.Now()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer close(t.done)
		defer cancel()
		res := e.run(ctx, t, state)
		e.finish(ctx, t, res, time.Since(started))
	}()
}

// --- running one torrent -------------------------------------------------------------------

type runResult struct {
	state    resume.State       // final saved state; zero if nothing was saved
	have     *bitfield.Bitfield // nil if the session never started
	up, down int64              // payload this run
	err      error
}

// run opens the torrent's storage, works out which pieces are good, then
// runs the session until ctx is cancelled or it fails. It saves resume data
// on start, periodically, on completion, and finally (clean) after the
// session has stopped.
func (e *Engine) run(ctx context.Context, t *entry, state resume.State) runResult {
	// Only this goroutine ever sets t.mi, so reading it here needs no lock.
	if t.mi == nil {
		var err error
		if state, err = e.fetchMetadata(ctx, t, state); err != nil {
			return runResult{err: err}
		}
	}
	st, have, err := e.prepare(ctx, t, state)
	if err != nil {
		return runResult{err: err}
	}
	defer st.Close()

	cfg := e.cfg.Session
	cfg.PeerID, cfg.Port, cfg.Logger, cfg.NoSeed = e.peerID, e.ln.Port(), e.log, false
	cfg.PeerOpts, cfg.UploadLimiter, cfg.Pacer = e.peerOpts(), e.up, e.pacer
	cfg.TorrentDownLimiter, cfg.TorrentUpLimiter = t.downLim, t.upLim
	cfg.PublicPort = e.publicPort
	if e.dht != nil { // only when set: a nil *dht.Dual in the interface isn't nil
		cfg.DHT = e.dht
	}
	cfg.IPv4Only = !e.cfg.EnableIPv6
	if e.cfg.WebSeedLocal {
		cfg.WebSeeds = webseed.NewClient(true)
	}
	prev := state
	prev.Fresh, prev.Existing, prev.Paused = false, false, false // from now on the files are ours

	// Session and saver are created and registered in one step under the
	// lock, with the file selection as it is *now*: SetFilesWanted may have
	// changed it while the data was being checked.
	e.mu.Lock()
	prev.Skip = append([]int(nil), t.state.Skip...)
	t.flagsTo(&prev)
	cfg.Wanted = t.wantLocked()
	cfg.UploadsPaused = t.uploadsPaused
	sess := torrent.New(t.mi, st, have, cfg)
	sess.AddPeers(t.bootstrap)
	t.bootstrap = nil
	saver := resume.NewSaver(e.store, t.mi, t.layout, st, &prev)
	snapshot := func() resume.Snapshot {
		s := sess.Stats()
		return resume.Snapshot{Have: sess.Have(), Uploaded: s.Uploaded, Downloaded: s.Downloaded,
			SeedingTime: time.Duration(t.seeded.Load())}
	}
	t.sess, t.saver, t.snapshot, t.checking = sess, saver, snapshot, false
	e.mu.Unlock()

	logErr := func(err error) { e.log.Warn("saving resume data", "torrent", t.mi.Info.Name, "err", err) }
	if err := saver.Save(snapshot(), false); err != nil {
		logErr(err)
	}
	e.ln.Add(sess)
	defer e.ln.Remove(sess)

	hctx, stopHelpers := context.WithCancel(ctx)
	var helpers sync.WaitGroup
	helpers.Add(2)
	go func() {
		defer helpers.Done()
		saver.Run(hctx, e.cfg.SaveEvery, snapshot, logErr)
	}()
	go func() { // on completion: save now, let the next download start, then watch seeding
		defer helpers.Done()
		select {
		case <-sess.Completed():
		case <-hctx.Done():
			return
		}
		if err := saver.Save(snapshot(), false); err != nil {
			logErr(err)
		}
		e.mu.Lock()
		e.scheduleLocked()
		e.mu.Unlock()
		e.watchSeeding(hctx, t)
	}()

	runErr := sess.Run(ctx)
	stopHelpers()
	helpers.Wait()

	e.mu.Lock()
	saver.Update(t.flagsTo)
	e.mu.Unlock()
	// Run has returned, so nothing writes any more: this save may be clean.
	final := snapshot()
	if err := saver.Save(final, runErr == nil); err != nil {
		logErr(err)
	}
	return runResult{state: saver.State(), have: final.Have, up: final.Uploaded, down: final.Downloaded, err: runErr}
}

// prepare opens storage and decides which pieces can be trusted.
func (e *Engine) prepare(ctx context.Context, t *entry, state resume.State) (*storage.Storage, *bitfield.Bitfield, error) {
	info := &t.mi.Info
	// A torrent that never ran must not adopt files it didn't create,
	// unless the user said the data there is theirs to reuse.
	allow := !state.Fresh || state.Existing
	e.mu.Lock()
	skip := t.skipLocked()
	e.mu.Unlock()
	st, err := storage.Open(t.layout, storage.Options{AllowExisting: allow, Skipped: skip})
	if errors.Is(err, storage.ErrExists) {
		return nil, nil, fmt.Errorf("%w (remove the torrent and add it again with -existing to reuse that data)", err)
	}
	if err != nil {
		return nil, nil, err
	}
	var have *bitfield.Bitfield
	switch {
	case state.Fresh && state.Existing:
		have, err = pieces.Recheck(ctx, st, info, nil)
	case state.Fresh:
		have = nil // nothing downloaded yet
	default:
		var rep resume.Report
		have, rep, err = resume.Restore(ctx, &state, t.mi, t.layout, st)
		for _, n := range rep.Notes {
			e.log.Info("resume check", "torrent", info.Name, "note", n)
		}
		if errors.Is(err, resume.ErrMismatch) {
			e.log.Warn("saved progress doesn't match; checking all data", "torrent", info.Name)
			have, err = pieces.Recheck(ctx, st, info, nil)
		}
	}
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	return st, have, nil
}

// finish records the outcome of a run and lets the queue move on.
func (e *Engine) finish(ctx context.Context, t *entry, r runResult, ranFor time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t.running, t.checking, t.sess, t.saver, t.snapshot, t.cancel = false, false, nil, nil, nil, nil
	if r.state.InfoHash != "" {
		skip := t.state.Skip // the live selection wins, even if the last save failed
		t.state = r.state
		t.state.Skip = skip
		t.seeded.Store(0) // now part of state.SeedSeconds
	}
	if r.have != nil {
		t.have = r.have
	}
	e.finished.up += r.up
	e.finished.down += r.down
	if r.err != nil && ctx.Err() == nil {
		e.failedLocked(t, r.err, ranFor)
	}
	// A choice made before the session started (or after its final save)
	// isn't in the saved state yet.
	if t.flagsDiffer() && !t.removing {
		e.persistLocked(t)
	}
	e.scheduleLocked()
}

// persistLocked writes t's state with its current paused flag. Used for
// torrents that aren't running (a running one's Saver does this).
func (e *Engine) persistLocked(t *entry) {
	t.flagsTo(&t.state)
	if err := e.store.Save(&t.state, t.raw()); err != nil {
		e.log.Warn("saving torrent state", "torrent", t.name(), "err", err)
	}
}
