package pieces

import (
	"math/bits"
	"math/rand/v2"
	"net/netip"
	"slices"
	"sync"

	"github.com/7Eshaan/Denco/internal/bitfield"
	"github.com/7Eshaan/Denco/internal/metainfo"
	"github.com/7Eshaan/Denco/internal/peer"
)

// Shared pools for power-of-two piece lengths from 1 KiB (1<<10) to 16 MiB
// (1<<24), so multiple sessions and restarts reuse warm multi-megabyte buffers.
const (
	minPoolShift = 10
	maxPoolShift = 24
)

var sharedPiecePools [maxPoolShift - minPoolShift + 1]sync.Pool

func init() {
	for s := minPoolShift; s <= maxPoolShift; s++ {
		sz := int64(1) << s
		sharedPiecePools[s-minPoolShift].New = func() any {
			b := make([]byte, sz)
			return &b
		}
	}
}

func piecePoolFor(pieceLen int64) *sync.Pool {
	if pieceLen >= 1<<minPoolShift && pieceLen <= 1<<maxPoolShift && pieceLen&(pieceLen-1) == 0 {
		return &sharedPiecePools[bits.TrailingZeros64(uint64(pieceLen))-minPoolShift]
	}
	return &sync.Pool{
		New: func() any {
			b := make([]byte, pieceLen)
			return &b
		},
	}
}

// PeerKey identifies a connected peer to the Manager.
type PeerKey = netip.AddrPort

// Config tunes the Manager. Zero values use defaults.
type Config struct {
	// MaxActiveBytes caps memory held by partly downloaded pieces
	// (default 128 MiB). At least 4 pieces may always be active.
	MaxActiveBytes int64
	// RandomFirst: pick pieces at random until this many are complete
	// (default 4), so we quickly have something to offer other peers.
	RandomFirst int
}

// Manager tracks which pieces we have, which are being downloaded, which
// blocks are requested from whom, and how many peers have each piece.
//
// Lifecycle of a piece:
//
//	missing → active (blocks requested/received) → pending (all blocks in,
//	awaiting hash check) → have        (or back to missing if the hash fails)
//
// Not safe for concurrent use: the torrent session goroutine owns it.
// ReleasePieceBuf is the one thread-safe method (pool return from hash workers).
type Manager struct {
	info *metainfo.Info
	have *bitfield.Bitfield
	want *bitfield.Bitfield // pieces of the files the user wants; nil = all (D44)
	busy *bitfield.Bitfield // have ∪ active ∪ pending

	avail       []int32         // number of connected peers having each piece
	active      map[int]*active // pieces being downloaded
	activeOrder []int           // sorted keys of active
	pending     map[int]bool    // complete in memory, being verified

	// O(1) byte/piece counters kept in sync with have and want.
	wantedPieces    int
	wantedHave      int
	wantedBytes     int64
	wantedHaveBytes int64

	maxActive   int
	randomFirst int
	noEndgame   bool // SetEndgame(false): never request a block twice
	rng         *rand.Rand
	piecePool   *sync.Pool // immutable pointer; holds *[]byte of len info.PieceLength
}

type active struct {
	data       []byte
	blocks     []blockState
	received   int // number of blocks done
	inFlight   int // number of !done blocks with >=1 owner
	firstUnreq int // hint: lowest block index that may be unrequested
	peers      map[PeerKey]peerTrack
}

type peerTrack struct {
	reqs        int
	contributed bool
}

type blockState struct {
	done     bool
	hasOwner bool
	owner    PeerKey
	extra    []PeerKey // only populated in endgame when >1 peer requested this block
}

func (b *blockState) hasPeer(p PeerKey) bool {
	if !b.hasOwner {
		return false
	}
	if b.owner == p {
		return true
	}
	return len(b.extra) > 0 && slices.Contains(b.extra, p)
}

func (b *blockState) addPeer(p PeerKey) (becameInFlight bool) {
	if !b.hasOwner {
		b.hasOwner = true
		b.owner = p
		return true
	}
	b.extra = append(b.extra, p)
	return false
}

func (b *blockState) removePeer(p PeerKey) (removed, nowIdle bool) {
	if !b.hasOwner {
		return false, false
	}
	if b.owner == p {
		if len(b.extra) > 0 {
			b.owner = b.extra[0]
			b.extra = slices.Delete(b.extra, 0, 1)
			return true, false
		}
		b.hasOwner = false
		b.owner = PeerKey{}
		return true, true
	}
	if k := slices.Index(b.extra, p); k >= 0 {
		b.extra = slices.Delete(b.extra, k, k+1)
		return true, false
	}
	return false, false
}

// NewManager starts from have (pieces already verified, e.g. from resume
// data); have is cloned. A nil have means nothing yet.
func NewManager(info *metainfo.Info, have *bitfield.Bitfield, cfg Config) *Manager {
	if have == nil {
		have = bitfield.New(info.NumPieces())
	} else {
		have = have.Clone()
	}
	budget := cfg.MaxActiveBytes
	if budget <= 0 {
		budget = 128 << 20
	}
	rf := cfg.RandomFirst
	if rf <= 0 {
		rf = 4
	}
	pieceLen := info.PieceLength
	m := &Manager{
		info:        info,
		have:        have,
		busy:        have.Clone(),
		avail:       make([]int32, info.NumPieces()),
		active:      make(map[int]*active),
		pending:     make(map[int]bool),
		maxActive:   max(4, int(budget/pieceLen)),
		randomFirst: rf,
		rng:         rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())),
		piecePool:   piecePoolFor(pieceLen),
	}
	m.recomputeWanted()
	return m
}

// ReleasePieceBuf returns a piece buffer handed out in Received.Data to the
// Manager's pool once the caller is completely done with it. Safe to call
// from any goroutine.
func (m *Manager) ReleasePieceBuf(buf []byte) {
	if int64(cap(buf)) == m.info.PieceLength {
		b := buf[:cap(buf)]
		m.piecePool.Put(&b)
	}
}

func (m *Manager) recomputeWanted() {
	n := m.info.NumPieces()
	if m.want == nil {
		m.wantedPieces = n
		m.wantedBytes = m.info.TotalLength
		m.wantedHave = m.have.Count()
		m.wantedHaveBytes = m.info.TotalLength - m.MissingBytes()
		return
	}
	m.wantedPieces = m.want.Count()
	m.wantedBytes = int64(m.wantedPieces) * m.info.PieceLength
	if n > 0 && m.want.Has(n-1) {
		m.wantedBytes -= m.info.PieceLength - m.info.PieceSize(n-1)
	}
	var haveCount int
	var haveBytes int64
	lastIdx := n - 1
	m.have.ForEachAvailable(m.want, nil, func(i int) bool {
		haveCount++
		if i == lastIdx {
			haveBytes += m.info.PieceSize(i)
		} else {
			haveBytes += m.info.PieceLength
		}
		return true
	})
	m.wantedHave = haveCount
	m.wantedHaveBytes = haveBytes
}

// --- state queries ------------------------------------------------------------

// Have returns a copy of the verified-pieces bitfield.
func (m *Manager) Have() *bitfield.Bitfield { return m.have.Clone() }

// HasPiece reports whether piece i is verified.
func (m *Manager) HasPiece(i int) bool { return m.have.Has(i) }

// Complete reports whether every *wanted* piece is verified: the download
// is finished, though with skipped files we are only a partial seed.
func (m *Manager) Complete() bool { return m.wantedHave == m.wantedPieces }

// HaveAll reports whether every piece of the torrent is verified (a full seed).
func (m *Manager) HaveAll() bool { return m.have.Full() }

// BytesLeft is the size of the wanted pieces not yet verified.
func (m *Manager) BytesLeft() int64 { return m.wantedBytes - m.wantedHaveBytes }

// MissingBytes is the size of every piece not yet verified, wanted or not
// (what trackers are told is "left", so they never count a partial seed
// as a seed).
func (m *Manager) MissingBytes() int64 {
	n := m.info.NumPieces()
	if n == 0 {
		return 0
	}
	missing := n - m.have.Count()
	if missing == 0 {
		return 0
	}
	bytes := int64(missing) * m.info.PieceLength
	if !m.have.Has(n - 1) {
		bytes -= m.info.PieceLength - m.info.PieceSize(n-1)
	}
	return bytes
}

// WantedBytes is the size of all wanted pieces.
func (m *Manager) WantedBytes() int64 { return m.wantedBytes }

// isWanted: piece i belongs to a file the user wants.
func (m *Manager) isWanted(i int) bool { return m.want == nil || m.want.Has(i) }

// SetWanted changes which pieces are wanted (nil = all). Active pieces that
// are no longer wanted are abandoned — their partial data is dropped — and
// returned, so the caller can cancel its outstanding requests for them.
// Pieces already verified stay verified.
func (m *Manager) SetWanted(want *bitfield.Bitfield) (abandoned []int) {
	if want != nil && want.Len() != m.info.NumPieces() {
		return nil // programming error; keep the old selection
	}
	if want != nil {
		want = want.Clone()
	}
	m.want = want
	m.recomputeWanted()

	keep := m.activeOrder[:0]
	for _, idx := range m.activeOrder {
		if !m.isWanted(idx) {
			a := m.active[idx]
			delete(m.active, idx)
			m.busy.Clear(idx)
			m.ReleasePieceBuf(a.data)
			abandoned = append(abandoned, idx)
			continue
		}
		keep = append(keep, idx)
	}
	m.activeOrder = keep
	return abandoned
}

// ActivePieces is the number of pieces being downloaded (for stats/tests).
func (m *Manager) ActivePieces() int { return len(m.active) }

// Availability returns how many connected peers have piece i.
func (m *Manager) Availability(i int) int { return int(m.avail[i]) }

// Interesting reports whether a peer with peerHas has anything we want.
// The session sends interested / not-interested based on this.
func (m *Manager) Interesting(peerHas *bitfield.Bitfield) bool {
	if m.Complete() {
		return false
	}
	found := false
	hasPending := len(m.pending) > 0
	peerHas.ForEachAvailable(m.want, m.have, func(i int) bool {
		if hasPending && m.pending[i] {
			return true
		}
		found = true
		return false
	})
	return found
}

// --- availability ---------------------------------------------------------------

// PeerBitfield records a peer's full bitfield (on connect).
func (m *Manager) PeerBitfield(b *bitfield.Bitfield) { m.addAvail(b, 1) }

// PeerGoneBitfield removes a peer's pieces from availability (on disconnect).
func (m *Manager) PeerGoneBitfield(b *bitfield.Bitfield) { m.addAvail(b, -1) }

// PeerHave records a have message.
func (m *Manager) PeerHave(i int) {
	if i >= 0 && i < len(m.avail) {
		m.avail[i]++
	}
}

func (m *Manager) addAvail(b *bitfield.Bitfield, d int32) {
	if b.Count() == 0 {
		return
	}
	if b.Full() {
		if d > 0 {
			for i := range m.avail {
				m.avail[i] += d
			}
		} else {
			for i := range m.avail {
				m.avail[i] = max(0, m.avail[i]+d)
			}
		}
		return
	}
	if d > 0 {
		b.ForEachSet(func(i int) bool {
			m.avail[i] += d
			return true
		})
	} else {
		b.ForEachSet(func(i int) bool {
			m.avail[i] = max(0, m.avail[i]+d)
			return true
		})
	}
}

// --- requesting -----------------------------------------------------------------

// NextRequests returns up to n blocks to request from peer p, which has the
// pieces in peerHas. Order of preference (DECISIONS D51):
//  1. unrequested blocks of pieces p already works on, or that nobody
//     works on any more (so each piece comes mostly from one peer and
//     finishes at that peer's pace, instead of waiting on many),
//  2. blocks of a newly started piece (rarest first, within the budget),
//  3. unrequested blocks of other peers' pieces,
//  4. endgame: blocks already requested from *other* peers, when nothing
//     else is left to ask for.
func (m *Manager) NextRequests(p PeerKey, peerHas *bitfield.Bitfield, n int) []peer.Block {
	if n <= 0 || m.Complete() {
		return nil
	}
	var out []peer.Block
	take := func(idx int, a *active, endgame bool) {
		if !endgame {
			if a.received+a.inFlight >= len(a.blocks) {
				return // all blocks done or already requested
			}
			for bi := a.firstUnreq; bi < len(a.blocks); bi++ {
				b := &a.blocks[bi]
				if b.done || b.hasOwner {
					if bi == a.firstUnreq {
						a.firstUnreq++
					}
					continue
				}
				if len(out) >= n {
					return
				}
				if b.addPeer(p) {
					a.inFlight++
				}
				pt := a.peers[p]
				pt.reqs++
				a.peers[p] = pt
				if bi == a.firstUnreq {
					a.firstUnreq++
				}
				if out == nil {
					out = make([]peer.Block, 0, n)
				}
				out = append(out, m.block(idx, bi))
			}
			return
		}
		for bi := range a.blocks {
			if len(out) >= n {
				return
			}
			b := &a.blocks[bi]
			if b.done || b.hasPeer(p) {
				continue
			}
			if b.addPeer(p) {
				a.inFlight++
			}
			pt := a.peers[p]
			pt.reqs++
			a.peers[p] = pt
			if out == nil {
				out = make([]peer.Block, 0, n)
			}
			out = append(out, m.block(idx, bi))
		}
	}

	// 1. Continue pieces this peer is already working on, and adopt pieces
	//    nobody is working on any more (their peer left or choked us).
	for _, idx := range m.activeOrder {
		if len(out) >= n {
			return out
		}
		if a := m.active[idx]; peerHas.Has(idx) && (a.worksOn(p) || a.orphaned()) {
			take(idx, a, false)
		}
	}
	// 2. Start new pieces.
	for len(out) < n {
		idx, ok := m.pickNew(peerHas)
		if !ok {
			break
		}
		take(idx, m.start(idx), false)
	}
	// 3. Help with other peers' pieces (memory budget reached, or nothing
	//    new this peer has).
	for _, idx := range m.activeOrder {
		if len(out) >= n {
			return out
		}
		if peerHas.Has(idx) {
			take(idx, m.active[idx], false)
		}
	}
	// 4. Endgame.
	if len(out) < n && !m.noEndgame && m.inEndgame() {
		for _, idx := range m.activeOrder {
			if len(out) >= n {
				break
			}
			if peerHas.Has(idx) {
				take(idx, m.active[idx], true)
			}
		}
	}
	return out
}

// SetEndgame turns endgame duplicate requests on (the default) or off.
// Under a download limit they only compete with each other for our own
// bandwidth: the session turns them off (DECISIONS D46).
func (m *Manager) SetEndgame(on bool) { m.noEndgame = !on }

// inEndgame: every missing piece is active or pending, and every block of
// every active piece has been requested.
func (m *Manager) inEndgame() bool {
	wantedMissing := m.wantedPieces - m.wantedHave
	if wantedMissing > len(m.active)+len(m.pending) {
		return false
	}
	wantedPending := len(m.pending)
	if m.want != nil && wantedPending > 0 {
		wantedPending = 0
		for idx := range m.pending {
			if m.want.Has(idx) {
				wantedPending++
			}
		}
	}
	if wantedMissing != len(m.active)+wantedPending {
		return false
	}
	for _, a := range m.active {
		if a.received+a.inFlight < len(a.blocks) {
			return false
		}
	}
	return true
}

// pickNew chooses a piece to start: random among candidates while we have
// fewer than randomFirst pieces, otherwise rarest-first with random
// tie-breaking. Respects the active-piece memory budget.
func (m *Manager) pickNew(peerHas *bitfield.Bitfield) (int, bool) {
	if len(m.active) >= m.maxActive && !m.abandonIdle() {
		return 0, false
	}
	random := m.have.Count()+len(m.pending) < m.randomFirst
	best, ties := -1, 0
	var bestAvail int32
	peerHas.ForEachAvailable(m.want, m.busy, func(i int) bool {
		var a int32
		if !random {
			a = m.avail[i]
		}
		switch {
		case best < 0 || a < bestAvail:
			best, bestAvail, ties = i, a, 1
		case a == bestAvail:
			// Reservoir sampling: each tied candidate wins with prob 1/ties.
			ties++
			if m.rng.IntN(ties) == 0 {
				best = i
			}
		}
		return true
	})
	return best, best >= 0
}

// abandonIdle frees one active slot held by a piece with no data and no
// outstanding requests (e.g. its peer disconnected). Reports success.
func (m *Manager) abandonIdle() bool {
	for i, idx := range m.activeOrder {
		a := m.active[idx]
		if a.received == 0 && a.inFlight == 0 {
			delete(m.active, idx)
			m.activeOrder = slices.Delete(m.activeOrder, i, i+1)
			m.busy.Clear(idx)
			m.ReleasePieceBuf(a.data)
			return true
		}
	}
	return false
}

func (m *Manager) start(idx int) *active {
	size := m.info.PieceSize(idx)
	nb := int((size + peer.BlockSize - 1) / peer.BlockSize)
	bp := m.piecePool.Get().(*[]byte)
	a := &active{
		data:   (*bp)[:size],
		blocks: make([]blockState, nb),
		peers:  make(map[PeerKey]peerTrack, 2),
	}
	m.active[idx] = a
	m.busy.Set(idx)
	pos, _ := slices.BinarySearch(m.activeOrder, idx)
	m.activeOrder = slices.Insert(m.activeOrder, pos, idx)
	return a
}

func (m *Manager) removeActive(idx int) {
	delete(m.active, idx)
	if pos, ok := slices.BinarySearch(m.activeOrder, idx); ok {
		m.activeOrder = slices.Delete(m.activeOrder, pos, pos+1)
	}
}

// worksOn: p has blocks of this piece requested or delivered.
func (a *active) worksOn(p PeerKey) bool {
	pt := a.peers[p]
	return pt.contributed || pt.reqs > 0
}

// orphaned: data has arrived but no block is requested from anyone, so
// nobody would finish the piece unless someone adopts it.
func (a *active) orphaned() bool {
	return a.received > 0 && a.inFlight == 0
}

func (m *Manager) block(idx, bi int) peer.Block {
	begin := int64(bi) * peer.BlockSize
	length := min(peer.BlockSize, m.info.PieceSize(idx)-begin)
	return peer.Block{Index: uint32(idx), Begin: uint32(begin), Length: uint32(length)}
}

// --- receiving ------------------------------------------------------------------

// Received is the outcome of BlockReceived.
type Received struct {
	// Accepted is false for blocks we didn't want: unknown piece, bad
	// offset/length, or a duplicate already received (normal in endgame).
	Accepted bool
	// Cancel lists other peers that were also asked for this block (endgame);
	// the session should send them a cancel message.
	Cancel []PeerKey
	// Complete is set when this block finished its piece. Data is then the
	// whole piece (ownership passes to the caller) and the piece is pending:
	// the caller must hash-check it and report back with PieceVerified.
	Complete     bool
	Data         []byte
	Contributors []PeerKey // peers that supplied blocks of this piece
}

// BlockReceived records block data from peer p.
func (m *Manager) BlockReceived(p PeerKey, index, begin uint32, data []byte) Received {
	a := m.active[int(index)]
	if a == nil || begin%peer.BlockSize != 0 {
		return Received{}
	}
	bi := int(begin / peer.BlockSize)
	if bi >= len(a.blocks) {
		return Received{}
	}
	want := m.block(int(index), bi)
	if uint32(len(data)) != want.Length || a.blocks[bi].done {
		return Received{}
	}

	b := &a.blocks[bi]
	copy(a.data[begin:], data)
	b.done = true
	a.received++

	res := Received{Accepted: true}
	if b.hasOwner {
		a.inFlight--
		decReq := func(o PeerKey) {
			if pt, ok := a.peers[o]; ok {
				pt.reqs--
				if pt.reqs <= 0 && !pt.contributed {
					delete(a.peers, o)
				} else {
					a.peers[o] = pt
				}
			}
		}
		if b.owner != p {
			res.Cancel = append(res.Cancel, b.owner)
		}
		decReq(b.owner)
		for _, o := range b.extra {
			if o != p {
				res.Cancel = append(res.Cancel, o)
			}
			decReq(o)
		}
		b.hasOwner = false
		b.owner = PeerKey{}
		b.extra = nil
	}
	pt := a.peers[p]
	pt.contributed = true
	a.peers[p] = pt

	if a.received == len(a.blocks) {
		m.removeActive(int(index))
		m.pending[int(index)] = true
		res.Complete = true
		res.Data = a.data
		res.Contributors = make([]PeerKey, 0, len(a.peers))
		for c, tr := range a.peers {
			if tr.contributed {
				res.Contributors = append(res.Contributors, c)
			}
		}
	}
	return res
}

// PieceVerified reports the hash check result for a pending piece. On
// success the piece becomes "have" (the caller should already have written
// it to disk); on failure it returns to missing and will be downloaded again.
func (m *Manager) PieceVerified(index int, ok bool) {
	if !m.pending[index] {
		return
	}
	delete(m.pending, index)
	if ok {
		if !m.have.Has(index) {
			m.have.Set(index)
			if m.isWanted(index) {
				m.wantedHave++
				m.wantedHaveBytes += m.info.PieceSize(index)
			}
		}
	} else {
		m.busy.Clear(index)
	}
}

// PeerRequestsDropped forgets every outstanding request to p (the peer
// choked us, timed out, or disconnected) so those blocks can be requested
// from someone else. It returns the dropped blocks.
func (m *Manager) PeerRequestsDropped(p PeerKey) []peer.Block {
	var dropped []peer.Block
	for _, idx := range m.activeOrder {
		a := m.active[idx]
		pt, ok := a.peers[p]
		if !ok || pt.reqs == 0 {
			continue
		}
		for bi := range a.blocks {
			b := &a.blocks[bi]
			if removed, nowIdle := b.removePeer(p); removed {
				if nowIdle {
					a.inFlight--
					if bi < a.firstUnreq {
						a.firstUnreq = bi
					}
				}
				dropped = append(dropped, m.block(idx, bi))
				pt.reqs--
				if pt.reqs == 0 {
					break
				}
			}
		}
		if pt.reqs <= 0 && !pt.contributed {
			delete(a.peers, p)
		} else {
			a.peers[p] = pt
		}
	}
	return dropped
}
