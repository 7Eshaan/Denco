// Package dht is a BitTorrent DHT node (BEP 5, "Mainline DHT"): a
// distributed table, spread over millions of clients, that maps info hashes
// to peers. It lets Denco find peers without any tracker — the only way a
// magnet link with just an info hash can start.
//
// Files:
//
//	server.go – Server: the UDP socket, sending queries, answering others, upkeep
//	lookup.go – iterative lookups (find_node, get_peers) and announce_peer
//	table.go  – routing table (k-buckets) and the store of announced peers
//	krpc.go   – message encoding, node IDs, compact node info
//	token.go  – announce tokens
//	state.go  – saving the node ID and good nodes between runs
//
// Concurrency: one reader goroutine owns the socket's read side; it answers
// queries itself (they are cheap) and hands responses to the waiting
// query by transaction ID. Lookups and the maintenance goroutine send
// queries concurrently; the table, token and peer store have their own
// mutexes. Close stops everything and waits. One Server serves one address
// family; Dual runs an IPv4 and an IPv6 node side by side (BEP 32, D60).
// See DECISIONS D42.
package dht

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/7Eshaan/Denco/internal/bencode"
	"github.com/7Eshaan/Denco/internal/compact"
)

// DefaultBootstrap are well-known routers used to join the DHT when no
// saved nodes are known.
var DefaultBootstrap = []string{
	"router.bittorrent.com:6881",
	"dht.transmissionbt.com:6881",
	"router.utorrent.com:6881",
	"dht.libtorrent.org:25401",
}

// Config configures a Server. Zero values use defaults.
type Config struct {
	// IPv6 makes this an IPv6 node (BEP 32): it listens on udp6, keeps its
	// own routing table of IPv6 nodes and exchanges "nodes6". Run one node
	// per address family (Dual).
	IPv6 bool
	Addr string // UDP address to listen on, e.g. ":6881"
	// Conn, if set, is used instead of opening Addr: a socket shared with
	// uTP (udpmux, D64). The Server closes it on Close.
	Conn      PacketConn
	Bootstrap []string // host:port routers; nil = none (tests); see DefaultBootstrap
	StateFile string   // where the node ID and good nodes are kept ("" = not saved)
	Logger    *slog.Logger

	QueryTimeout  time.Duration // one query; default 3s
	MaintainEvery time.Duration // ping questionable nodes, re-bootstrap if needed; default 1m
	RefreshEvery  time.Duration // random lookups to keep the table fresh; default 15m
	MaxQPS        int           // incoming queries per second we answer; default 500
}

// PacketConn is the part of a UDP socket the node uses; *net.UDPConn and
// udpmux.Endpoint have it.
type PacketConn interface {
	ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error)
	WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error)
	LocalAddr() net.Addr
	Close() error
}

// Server is one DHT node.
type Server struct {
	cfg   Config
	v6    bool // an IPv6 node (BEP 32)
	log   *slog.Logger
	conn  PacketConn
	id    ID
	idStr string // string(id[:]), precomputed once
	table *table
	tok   *tokens
	store *peerStore

	mu      sync.Mutex
	pending map[uint16]*pendingQuery // by 2-byte big-endian transaction ID
	nextTID uint16
	routers map[netip.AddrPort]bool // resolved bootstrap addresses: never in the table
	filled  [160]time.Time          // last targeted lookup per bucket (fillBuckets)

	verifying sync.Map      // addresses being pinged before joining the table
	verifySem chan struct{} // bounds those pings

	qpsSecond atomic.Int64 // unix second of the current incoming-query window
	qpsCount  atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type pendingQuery struct {
	addr netip.AddrPort
	ch   chan msg
}

func family(v6 bool) string {
	if v6 {
		return "IPv6"
	}
	return "IPv4"
}

// IPv6 reports whether this is the IPv6 node.
func (s *Server) IPv6() bool { return s.v6 }

// ErrClosed is returned by queries after Close.
var ErrClosed = errors.New("dht: closed")

var errTimeout = errors.New("dht: query timed out")

// Open starts a node: it binds the UDP port, loads saved state and starts
// joining the DHT in the background.
func Open(cfg Config) (*Server, error) {
	if cfg.QueryTimeout <= 0 {
		cfg.QueryTimeout = 3 * time.Second
	}
	if cfg.MaintainEvery <= 0 {
		cfg.MaintainEvery = time.Minute
	}
	if cfg.RefreshEvery <= 0 {
		cfg.RefreshEvery = 15 * time.Minute
	}
	if cfg.MaxQPS <= 0 {
		cfg.MaxQPS = 500
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	network := "udp4"
	if cfg.IPv6 {
		network = "udp6" // IPv6 only: the IPv4 node is a separate Server
	}
	conn := cfg.Conn
	if conn == nil {
		ua, err := net.ResolveUDPAddr(network, cfg.Addr)
		if err != nil {
			return nil, fmt.Errorf("dht: %w", err)
		}
		uc, err := net.ListenUDP(network, ua)
		if err != nil {
			return nil, fmt.Errorf("dht: %w", err)
		}
		conn = uc
	}
	st := loadState(cfg.StateFile, log)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg: cfg, v6: cfg.IPv6, log: log.With("component", "dht", "family", family(cfg.IPv6)), conn: conn, id: st.id, idStr: string(st.id[:]),
		table: newTable(st.id), tok: newTokens(time.Now), store: newPeerStore(),
		pending: map[uint16]*pendingQuery{}, routers: map[netip.AddrPort]bool{},
		verifySem: make(chan struct{}, 16),
		ctx:       ctx, cancel: cancel,
	}
	var nodes []NodeInfo
	for _, n := range st.nodes { // a state file of the other family loads nothing
		if isFamily(n.Addr, cfg.IPv6) {
			nodes = append(nodes, n)
		}
	}
	s.table.load(nodes)
	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.readLoop() }()
	go func() { defer s.wg.Done(); s.maintain() }()
	return s, nil
}

// Close stops the node and saves its state.
func (s *Server) Close() error {
	s.mu.Lock() // verify adds to wg under mu, so none can start after this
	s.cancel()
	s.mu.Unlock()
	err := s.conn.Close()
	s.wg.Wait()
	s.saveState()
	return err
}

// ID is this node's ID.
func (s *Server) ID() ID { return s.id }

// Port is the UDP port the node listens on.
func (s *Server) Port() uint16 { return uint16(s.conn.LocalAddr().(*net.UDPAddr).Port) }

// Addr is the node's local address (useful in tests).
func (s *Server) Addr() netip.AddrPort {
	return s.conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// Stats describes the node.
type Stats struct {
	Nodes, GoodNodes int // in the routing table
	Torrents, Peers  int // announced to us and stored
}

// Stats returns a snapshot.
func (s *Server) Stats() Stats {
	var st Stats
	st.Nodes, st.GoodNodes = s.table.counts(time.Now())
	st.Torrents, st.Peers = s.store.counts()
	return st
}

// AddNode is a hint that a DHT node may run at addr (a peer's PORT
// message). It is pinged, and joins the table only if it answers.
func (s *Server) AddNode(addr netip.AddrPort) {
	if compact.Usable(addr) && isFamily(addr, s.v6) {
		s.verify(NodeInfo{Addr: addr}, true)
	}
}

// --- sending queries --------------------------------------------------------------

// query sends one query and waits for the answer. A response updates the
// routing table; a timeout counts against the node.
func (s *Server) query(ctx context.Context, addr netip.AddrPort, method string, args map[string]any) (msg, error) {
	args["id"] = s.idStr
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return msg{}, ErrClosed
	}
	var tidNum uint16
	for { // two bytes, as most clients use; skip any still in flight
		s.nextTID++
		tidNum = s.nextTID
		if s.pending[tidNum] == nil {
			break
		}
	}
	p := &pendingQuery{addr: addr, ch: make(chan msg, 1)}
	s.pending[tidNum] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, tidNum)
		s.mu.Unlock()
	}()

	var tidBuf [2]byte
	binary.BigEndian.PutUint16(tidBuf[:], tidNum)
	if _, err := s.conn.WriteToUDPAddrPort(encodeQuery(string(tidBuf[:]), method, args), addr); err != nil {
		return msg{}, fmt.Errorf("dht: sending to %s: %w", addr, err)
	}
	t := time.NewTimer(s.cfg.QueryTimeout)
	defer t.Stop()
	select {
	case m := <-p.ch:
		if m.kind == "e" {
			return m, fmt.Errorf("dht: %s answered error %d: %s", addr, m.code, m.text)
		}
		if !s.isRouter(addr) {
			s.table.seen(NodeInfo{ID: m.id, Addr: addr}, time.Now())
		}
		return m, nil
	case <-t.C:
		s.table.failed(addr)
		return msg{}, errTimeout
	case <-ctx.Done():
		return msg{}, ctx.Err()
	case <-s.ctx.Done():
		return msg{}, ErrClosed
	}
}

func (s *Server) ping(ctx context.Context, addr netip.AddrPort) (msg, error) {
	return s.query(ctx, addr, "ping", map[string]any{})
}

// verify pings a node we heard of (it queried us, or a peer named it) and
// so lets it into the table if it answers. Bounded and deduplicated; with
// force, also when its bucket looks full (a PORT hint has no ID yet).
func (s *Server) verify(n NodeInfo, force bool) {
	if s.isRouter(n.Addr) || (!force && (s.table.has(n) || !s.table.room(n.ID))) {
		return
	}
	if _, busy := s.verifying.LoadOrStore(n.Addr, true); busy {
		return
	}
	select {
	case s.verifySem <- struct{}{}:
	default:
		s.verifying.Delete(n.Addr)
		return // enough pings in flight; it'll come round again
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		<-s.verifySem
		s.verifying.Delete(n.Addr)
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer func() { <-s.verifySem; s.verifying.Delete(n.Addr) }()
		s.ping(s.ctx, n.Addr) // query() records the answer in the table
	}()
}

func (s *Server) isRouter(a netip.AddrPort) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.routers[a]
}

// --- receiving ----------------------------------------------------------------------

func (s *Server) readLoop() {
	buf := make([]byte, 4096)
	for {
		n, from, err := s.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue // e.g. ICMP errors surfacing on some OSes
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		m, err := decode(buf[:n])
		if err != nil {
			continue // garbage: ignore silently, as BEP 5 clients do
		}
		switch m.kind {
		case "q":
			if s.allowQuery() {
				s.answer(m, from)
			}
		default:
			if len(m.tid) == 2 {
				tidNum := uint16(m.tid[0])<<8 | uint16(m.tid[1])
				s.mu.Lock()
				p := s.pending[tidNum]
				s.mu.Unlock()
				if p != nil && p.addr == from { // the right tid from the right node
					select {
					case p.ch <- m:
					default:
					}
				}
			}
		}
	}
}

// allowQuery is a per-second cap on queries we answer.
func (s *Server) allowQuery() bool {
	now := time.Now().Unix()
	if s.qpsSecond.Swap(now) != now {
		s.qpsCount.Store(0)
	}
	return s.qpsCount.Add(1) <= int64(s.cfg.MaxQPS)
}

// answer handles a query from another node.
func (s *Server) answer(m msg, from netip.AddrPort) {
	reply := func(r map[string]any) {
		r["id"] = s.idStr
		s.conn.WriteToUDPAddrPort(encodeResponse(m.tid, r), from)
	}
	fail := func(code int, text string) {
		s.conn.WriteToUDPAddrPort(encodeError(m.tid, code, text), from)
	}
	switch m.method {
	case "ping":
		reply(map[string]any{})
	case "find_node":
		target, ok := m.hash("target")
		if !ok {
			fail(errProtocol, "bad target")
			return
		}
		reply(map[string]any{nodesKey(s.v6): encodeNodes(s.table.closest(target, K), s.v6)})
	case "get_peers":
		hash, ok := m.hash("info_hash")
		if !ok {
			fail(errProtocol, "bad info_hash")
			return
		}
		r := map[string]any{"token": s.tok.issue(from.Addr())}
		if peers := s.store.get(hash, time.Now()); len(peers) > 0 {
			values := make([]any, len(peers))
			for i, p := range peers {
				values[i] = string(compact.Append(nil, p))
			}
			r["values"] = values
		}
		r[nodesKey(s.v6)] = encodeNodes(s.table.closest(hash, K), s.v6)
		reply(r)
	case "announce_peer":
		hash, ok := m.hash("info_hash")
		tok, _ := bencode.GetString(m.body, "token")
		port, _ := bencode.GetInt(m.body, "port")
		implied, _ := bencode.GetInt(m.body, "implied_port")
		if implied == 1 {
			port = int64(from.Port())
		}
		switch {
		case !ok || port <= 0 || port > 65535:
			fail(errProtocol, "bad announce")
			return
		case !s.tok.valid(tok, from.Addr()):
			fail(errProtocol, "bad token")
			return
		}
		s.store.add(hash, netip.AddrPortFrom(from.Addr(), uint16(port)), time.Now())
		reply(map[string]any{})
	default:
		fail(errMethod, "method unknown")
		return
	}
	s.verify(NodeInfo{ID: m.id, Addr: from}, false)
}

// --- upkeep -------------------------------------------------------------------------

// maintain joins the DHT, then keeps the table healthy: questionable nodes
// are pinged (so failing ones can be replaced), the table is re-filled from
// the routers when it runs low, and random lookups refresh it.
func (s *Server) maintain() {
	s.bootstrap()
	tick := time.NewTicker(s.cfg.MaintainEvery)
	defer tick.Stop()
	lastRefresh := time.Now()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-tick.C:
			var wg sync.WaitGroup
			for _, n := range s.table.questionable(now, 16) {
				wg.Add(1)
				go func() { defer wg.Done(); s.ping(s.ctx, n.Addr) }()
			}
			wg.Wait()
			s.store.expire(now)
			_, good := s.table.counts(now)
			switch {
			case good < K:
				s.bootstrap()
			case good < growUntil:
				s.fillBuckets(growLookups)
			case now.Sub(lastRefresh) >= s.cfg.RefreshEvery:
				lastRefresh = now
				s.lookup(s.ctx, NewID(), false)
				s.saveState()
			}
		}
	}
}

// bootstrap resolves the routers and looks up our own ID, which fills the
// buckets near us (and tells nodes near us that we exist).
func (s *Server) bootstrap() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	for _, hp := range s.cfg.Bootstrap {
		host, port, err := net.SplitHostPort(hp)
		if err != nil {
			continue
		}
		ipNet := "ip4"
		if s.v6 {
			ipNet = "ip6"
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, ipNet, host)
		if err != nil {
			s.log.Debug("bootstrap router unresolved", "router", hp, "err", err)
			continue
		}
		var p uint16
		fmt.Sscan(port, &p)
		s.mu.Lock()
		for _, ip := range ips {
			s.routers[netip.AddrPortFrom(ip.Unmap(), p)] = true
		}
		s.mu.Unlock()
	}
	s.lookup(s.ctx, s.id, false)
	s.fillBuckets(growLookups)
	all, good := s.table.counts(time.Now())
	s.log.Debug("bootstrap done", "nodes", all, "good", good)
}

// Filling the table (D42). Looking up our own ID only fills the buckets
// near us, and a random ID lands in bucket 0 half the time, so instead we
// look up a random ID *inside* each bucket that has room. Until the table
// has growUntil good nodes this runs every maintenance round, but each
// bucket is tried at most once per RefreshEvery (as Kademlia refreshes
// buckets): a network too small to fill a bucket isn't asked again and
// again.
const (
	growUntil    = 100 // good nodes; a full table on the public DHT holds ~150–200
	growLookups  = 8   // bucket lookups per round, growParallel at a time
	growParallel = 4
)

// fillBuckets runs lookups aimed at up to n sparse buckets not tried
// recently, shallowest first.
func (s *Server) fillBuckets(n int) {
	now := time.Now()
	var buckets []int
	s.mu.Lock()
	for _, b := range s.table.sparse() {
		if len(buckets) < n && now.Sub(s.filled[b]) >= s.cfg.RefreshEvery {
			s.filled[b] = now
			buckets = append(buckets, b)
		}
	}
	s.mu.Unlock()
	sem := make(chan struct{}, growParallel)
	var wg sync.WaitGroup
	for _, b := range buckets {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if res := s.lookup(s.ctx, idInBucket(s.id, b), false); len(res.closest) == 0 {
				// Reached no one (e.g. the routers were busy): not a real
				// try, so the bucket may be tried again next round.
				s.mu.Lock()
				s.filled[b] = time.Time{}
				s.mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

func (s *Server) routerList() []netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]netip.AddrPort, 0, len(s.routers))
	for a := range s.routers {
		out = append(out, a)
	}
	return out
}
