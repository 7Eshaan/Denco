package peer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// MessageID identifies a peer wire message. On the wire every message is
// <4-byte big-endian length><1-byte id><payload>; length 0 is a keep-alive.
type MessageID uint8

const (
	MsgChoke         MessageID = 0
	MsgUnchoke       MessageID = 1
	MsgInterested    MessageID = 2
	MsgNotInterested MessageID = 3
	MsgHave          MessageID = 4 // payload: piece index
	MsgBitfield      MessageID = 5 // payload: bitfield bytes
	MsgRequest       MessageID = 6 // payload: index, begin, length
	MsgPiece         MessageID = 7 // payload: index, begin, block
	MsgCancel        MessageID = 8 // payload: index, begin, length
	MsgPort          MessageID = 9 // payload: DHT port (BEP 5)
	MsgExtended      MessageID = 20
)

var messageNames = map[MessageID]string{
	MsgChoke: "choke", MsgUnchoke: "unchoke", MsgInterested: "interested",
	MsgNotInterested: "not-interested", MsgHave: "have", MsgBitfield: "bitfield",
	MsgRequest: "request", MsgPiece: "piece", MsgCancel: "cancel",
	MsgPort: "port", MsgExtended: "extended",
}

func (id MessageID) String() string {
	if s, ok := messageNames[id]; ok {
		return s
	}
	return fmt.Sprintf("unknown(%d)", uint8(id))
}

// MaxMessageLen caps an incoming message (id + payload). The largest
// legitimate messages are bitfields of huge torrents (~1 MB for 8M pieces)
// and 16 KiB piece blocks, so 2 MiB leaves headroom while stopping a peer
// from making us allocate gigabytes.
const MaxMessageLen = 2 << 20

// BlockSize is the standard request size. Nearly every client uses 16 KiB
// and many disconnect peers that request more.
const BlockSize = 16 * 1024

// piecePayloadCap is the pooled buffer size for standard 16 KiB piece payloads
// (4-byte index + 4-byte begin + 16 KiB block).
const piecePayloadCap = 8 + BlockSize

var piecePayloadPool = sync.Pool{
	New: func() any {
		b := make([]byte, piecePayloadCap)
		return &b
	},
}

// ErrMessageTooLarge is returned by ReadMessage for oversized messages.
var ErrMessageTooLarge = errors.New("peer: message too large")

// ErrBadPayload is wrapped when a message's payload doesn't fit its type.
var ErrBadPayload = errors.New("peer: bad message payload")

// Message is one decoded wire message. A nil *Message means keep-alive.
type Message struct {
	ID      MessageID
	Payload []byte
	poolBuf *[]byte  // non-nil when Payload is backed by piecePayloadPool
	inline  [12]byte // inline storage for small fixed payloads (have/request/cancel/port)
}

// Release returns m's pooled payload buffer (if any) for reuse. Safe to call
// on nil or non-pooled messages, and idempotent. The caller must not access
// m.Payload after Release.
func (m *Message) Release() {
	if m == nil || m.poolBuf == nil {
		return
	}
	bp := m.poolBuf
	m.poolBuf = nil
	m.Payload = nil
	*bp = (*bp)[:cap(*bp)]
	piecePayloadPool.Put(bp)
}

// ReadMessage reads one message. It returns (nil, nil) for a keep-alive.
func ReadMessage(r io.Reader) (*Message, error) {
	return readMessage(r, false)
}

func readMessage(r io.Reader, poolPieces bool) (*Message, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:4]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	if n == 0 {
		return nil, nil
	}
	if n > MaxMessageLen {
		return nil, fmt.Errorf("%w: %d bytes", ErrMessageTooLarge, n)
	}
	if _, err := io.ReadFull(r, hdr[4:5]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	id := MessageID(hdr[4])
	payloadLen := n - 1
	if payloadLen == 0 {
		return &Message{ID: id}, nil
	}
	if payloadLen <= uint32(len(Message{}.inline)) {
		m := &Message{ID: id}
		m.Payload = m.inline[:payloadLen]
		if _, err := io.ReadFull(r, m.Payload); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return m, nil
	}
	if poolPieces && id == MsgPiece && payloadLen <= piecePayloadCap {
		bp := piecePayloadPool.Get().(*[]byte)
		buf := (*bp)[:payloadLen]
		if _, err := io.ReadFull(r, buf); err != nil {
			*bp = (*bp)[:cap(*bp)]
			piecePayloadPool.Put(bp)
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return &Message{ID: id, Payload: buf, poolBuf: bp}, nil
	}
	buf := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return &Message{ID: id, Payload: buf}, nil
}

// writeMessage writes m directly to w without intermediate allocation or copy.
func writeMessage(w io.Writer, m *Message) error {
	if m == nil {
		var keepAlive [4]byte
		_, err := w.Write(keepAlive[:])
		return err
	}
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(1+len(m.Payload)))
	hdr[4] = byte(m.ID)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(m.Payload) > 0 {
		if _, err := w.Write(m.Payload); err != nil {
			return err
		}
	}
	return nil
}

// Marshal returns the full wire form, including the length prefix.
// A nil message marshals to a keep-alive.
func (m *Message) Marshal() []byte {
	if m == nil {
		return make([]byte, 4)
	}
	buf := make([]byte, 5+len(m.Payload))
	binary.BigEndian.PutUint32(buf, uint32(1+len(m.Payload)))
	buf[4] = byte(m.ID)
	copy(buf[5:], m.Payload)
	return buf
}

func (m *Message) String() string {
	if m == nil {
		return "keep-alive"
	}
	return fmt.Sprintf("%s(%d bytes)", m.ID, len(m.Payload))
}

// --- Constructors --------------------------------------------------------

func simple(id MessageID) *Message { return &Message{ID: id} }

func Choke() *Message         { return simple(MsgChoke) }
func Unchoke() *Message       { return simple(MsgUnchoke) }
func Interested() *Message    { return simple(MsgInterested) }
func NotInterested() *Message { return simple(MsgNotInterested) }

// Have announces that we completed piece index.
func Have(index uint32) *Message {
	m := &Message{ID: MsgHave}
	binary.BigEndian.PutUint32(m.inline[:4], index)
	m.Payload = m.inline[:4]
	return m
}

// BitfieldMsg sends our full piece set (wire-format bytes).
func BitfieldMsg(bits []byte) *Message {
	return &Message{ID: MsgBitfield, Payload: append([]byte(nil), bits...)}
}

// Block identifies a range inside a piece (used by request and cancel).
type Block struct {
	Index, Begin, Length uint32
}

func blockMsg(id MessageID, b Block) *Message {
	m := &Message{ID: id}
	binary.BigEndian.PutUint32(m.inline[0:], b.Index)
	binary.BigEndian.PutUint32(m.inline[4:], b.Begin)
	binary.BigEndian.PutUint32(m.inline[8:], b.Length)
	m.Payload = m.inline[:12]
	return m
}

// Request asks the peer for block b.
func Request(b Block) *Message { return blockMsg(MsgRequest, b) }

// Cancel withdraws an earlier request.
func Cancel(b Block) *Message { return blockMsg(MsgCancel, b) }

// Piece sends block data.
func Piece(index, begin uint32, data []byte) *Message {
	p := make([]byte, 8+len(data))
	binary.BigEndian.PutUint32(p[0:], index)
	binary.BigEndian.PutUint32(p[4:], begin)
	copy(p[8:], data)
	return &Message{ID: MsgPiece, Payload: p}
}

// NewPooledPiece allocates a piece message backed by the block buffer pool
// (when length <= BlockSize) and returns the message along with the writable
// block-data slice m.Payload[8:]. The caller must send m to at most one Conn
// (whose writer releases the buffer) or call m.Release() if not sent.
func NewPooledPiece(index, begin, length uint32) (*Message, []byte) {
	if length <= BlockSize {
		bp := piecePayloadPool.Get().(*[]byte)
		p := (*bp)[:8+length]
		binary.BigEndian.PutUint32(p[0:], index)
		binary.BigEndian.PutUint32(p[4:], begin)
		return &Message{ID: MsgPiece, Payload: p, poolBuf: bp}, p[8:]
	}
	p := make([]byte, 8+length)
	binary.BigEndian.PutUint32(p[0:], index)
	binary.BigEndian.PutUint32(p[4:], begin)
	return &Message{ID: MsgPiece, Payload: p}, p[8:]
}

// Port tells the peer our DHT port.
func Port(port uint16) *Message {
	m := &Message{ID: MsgPort}
	binary.BigEndian.PutUint16(m.inline[:2], port)
	m.Payload = m.inline[:2]
	return m
}

// Extended sends a BEP 10 extension message; extID 0 is the extension handshake.
func Extended(extID uint8, payload []byte) *Message {
	return &Message{ID: MsgExtended, Payload: append([]byte{extID}, payload...)}
}

// --- Parsers ---------------------------------------------------------------

func expect(m *Message, id MessageID) error {
	if m == nil || m.ID != id {
		return fmt.Errorf("%w: expected %s, got %s", ErrBadPayload, id, m)
	}
	return nil
}

// ParseHave returns the piece index of a have message.
func ParseHave(m *Message) (uint32, error) {
	if err := expect(m, MsgHave); err != nil {
		return 0, err
	}
	if len(m.Payload) != 4 {
		return 0, fmt.Errorf("%w: have payload %d bytes", ErrBadPayload, len(m.Payload))
	}
	return binary.BigEndian.Uint32(m.Payload), nil
}

// ParseBlock decodes a request or cancel message.
func ParseBlock(m *Message) (Block, error) {
	if m == nil || (m.ID != MsgRequest && m.ID != MsgCancel) {
		return Block{}, fmt.Errorf("%w: expected request/cancel, got %s", ErrBadPayload, m)
	}
	if len(m.Payload) != 12 {
		return Block{}, fmt.Errorf("%w: %s payload %d bytes", ErrBadPayload, m.ID, len(m.Payload))
	}
	return Block{
		Index:  binary.BigEndian.Uint32(m.Payload[0:]),
		Begin:  binary.BigEndian.Uint32(m.Payload[4:]),
		Length: binary.BigEndian.Uint32(m.Payload[8:]),
	}, nil
}

// ParsePiece decodes a piece message. data aliases m.Payload.
func ParsePiece(m *Message) (index, begin uint32, data []byte, err error) {
	if err := expect(m, MsgPiece); err != nil {
		return 0, 0, nil, err
	}
	if len(m.Payload) < 8 {
		return 0, 0, nil, fmt.Errorf("%w: piece payload %d bytes", ErrBadPayload, len(m.Payload))
	}
	return binary.BigEndian.Uint32(m.Payload[0:]), binary.BigEndian.Uint32(m.Payload[4:]), m.Payload[8:], nil
}

// ParsePort decodes a port message.
func ParsePort(m *Message) (uint16, error) {
	if err := expect(m, MsgPort); err != nil {
		return 0, err
	}
	if len(m.Payload) != 2 {
		return 0, fmt.Errorf("%w: port payload %d bytes", ErrBadPayload, len(m.Payload))
	}
	return binary.BigEndian.Uint16(m.Payload), nil
}

// ParseExtended splits an extended message into its extension ID and body.
func ParseExtended(m *Message) (extID uint8, body []byte, err error) {
	if err := expect(m, MsgExtended); err != nil {
		return 0, nil, err
	}
	if len(m.Payload) < 1 {
		return 0, nil, fmt.Errorf("%w: empty extended message", ErrBadPayload)
	}
	return m.Payload[0], m.Payload[1:], nil
}
