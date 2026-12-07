package srt

import (
	"testing"
	"time"

	"github.com/datarhei/gosrt/circular"
	"github.com/datarhei/gosrt/congestion"
	"github.com/datarhei/gosrt/congestion/live"
	"github.com/datarhei/gosrt/crypto"
	"github.com/datarhei/gosrt/packet"
	"github.com/stretchr/testify/require"
)

type undecryptTest struct {
	t         *testing.T
	c         *srtConn
	cr        crypto.Crypto
	recv      congestion.Receiver
	ack       uint32
	naks      [][]uint32
	delivered [][]byte
}

func newUndecryptTest(t *testing.T) *undecryptTest {
	u := &undecryptTest{t: t}

	u.recv = live.NewReceiver(live.ReceiveConfig{
		InitialSequenceNumber: circular.New(100, packet.MAX_SEQUENCENUMBER),
		PeriodicACKInterval:   10,
		PeriodicNAKInterval:   20,
		OnSendACK:             func(seq circular.Number, _ bool) { u.ack = seq.Val() },
		OnSendNAK: func(seqs []circular.Number) {
			l := []uint32{}
			for _, seq := range seqs {
				l = append(l, seq.Val())
			}
			u.naks = append(u.naks, l)
		},
		OnDeliver: func(p packet.Packet) {
			u.delivered = append(u.delivered, p.Data())
		},
	})

	var err error
	u.cr, err = crypto.New(16)
	require.NoError(t, err)
	require.NoError(t, u.cr.GenerateSEK(packet.EvenKeyEncrypted))

	u.c = &srtConn{
		recv:            u.recv,
		snd:             live.NewSender(live.SendConfig{InitialSequenceNumber: circular.New(0, packet.MAX_SEQUENCENUMBER)}),
		crypto:          u.cr,
		config:          DefaultConfig(),
		start:           time.Now(),
		tsbpdDelay:      1_000_000_000, // no delivery until tick() with undecryptTestLate
		peerIdleTimeout: time.NewTimer(time.Hour),
		logger:          NewLogger(nil),
	}
	t.Cleanup(func() { u.c.peerIdleTimeout.Stop() })

	return u
}

const undecryptTestLate = uint64(100_000_000_000)

func (u *undecryptTest) push(seq uint32, key packet.PacketEncryption, data string) {
	p := packet.NewPacket(nil)
	p.Header().PacketSequenceNumber = circular.New(seq, packet.MAX_SEQUENCENUMBER)
	p.Header().MessageNumber = seq
	p.Header().KeyBaseEncryptionFlag = key

	payload := []byte(data)
	if key == packet.EvenKeyEncrypted {
		require.NoError(u.t, u.cr.EncryptOrDecryptPayload(payload, key, seq))
	}
	p.SetData(payload)

	u.c.handlePacket(p)
}

func (u *undecryptTest) stats() StatisticsAccumulated {
	s := &Statistics{}
	u.c.Stats(s)
	return s.Accumulated
}

const invalidKey = packet.PacketEncryption(3) // can't be decrypted

func TestUndecryptedPacketIsIgnored(t *testing.T) {
	u := newUndecryptTest(t)

	u.push(100, packet.EvenKeyEncrypted, "a")
	u.push(101, packet.UnencryptedPacket, "injected")
	u.push(102, invalidKey, "garbage")
	u.push(103, packet.EvenKeyEncrypted, "d")

	// As libsrt, they are counted as received and as undecrypted, but not as dropped
	s := u.stats()
	require.Equal(t, uint64(4), s.PktRecv)
	require.Equal(t, uint64(2), s.PktRecvUnique)
	require.Equal(t, uint64(2), s.PktRecvUndecrypt)
	require.Equal(t, uint64(0), s.PktRecvDrop)

	// They are treated as never received: the gap is reported and holds the ACK. As in libsrt, they
	// arrived, so they are not counted as loss.
	require.Equal(t, [][]uint32{{101, 102}}, u.naks)
	require.Equal(t, uint64(0), s.PktRecvLoss)

	u.recv.Tick(1000)
	require.Equal(t, uint32(101), u.ack)

	// The retransmissions fill the gap
	u.push(101, packet.EvenKeyEncrypted, "b")
	u.push(102, packet.EvenKeyEncrypted, "c")

	u.recv.Tick(2000)
	require.Equal(t, uint32(104), u.ack)

	u.recv.Tick(undecryptTestLate)
	require.Equal(t, [][]byte{[]byte("a"), []byte("b"), []byte("c"), []byte("d")}, u.delivered)

	s = u.stats()
	require.Equal(t, uint64(0), s.PktRecvDrop)
	require.Equal(t, uint64(0), s.PktRecvLost)
}

func TestInjectedPacketDoesNotReplaceRealPacket(t *testing.T) {
	u := newUndecryptTest(t)

	u.push(100, packet.EvenKeyEncrypted, "a")
	u.push(101, packet.UnencryptedPacket, "injected") // arrives before the real packet
	u.push(101, packet.EvenKeyEncrypted, "b")
	u.push(102, packet.EvenKeyEncrypted, "c")

	require.Empty(t, u.naks)

	u.recv.Tick(undecryptTestLate)
	require.Equal(t, [][]byte{[]byte("a"), []byte("b"), []byte("c")}, u.delivered)

	s := u.stats()
	require.Equal(t, uint64(1), s.PktRecvUndecrypt)
	require.Equal(t, uint64(0), s.PktRecvLoss)
	require.Equal(t, uint64(0), s.PktRecvDrop)
}

func TestUndecryptedPacketNotRecovered(t *testing.T) {
	u := newUndecryptTest(t)

	u.push(100, packet.EvenKeyEncrypted, "a")
	u.push(101, invalidKey, "garbage")
	u.push(102, packet.EvenKeyEncrypted, "c")

	// Without a retransmission the packet is skipped when it's too late, and only then counted as dropped
	require.Equal(t, uint64(0), u.stats().PktRecvDrop)

	u.recv.Tick(undecryptTestLate)
	u.recv.Tick(undecryptTestLate + 10_000)
	require.Equal(t, [][]byte{[]byte("a"), []byte("c")}, u.delivered)

	s := u.stats()
	require.Equal(t, uint64(1), s.PktRecvLost)
	require.Equal(t, uint64(1), s.PktRecvDrop)
}

func TestUndecryptedPacketsOnly(t *testing.T) {
	u := newUndecryptTest(t)

	u.push(100, packet.EvenKeyEncrypted, "a")
	for seq := uint32(101); seq <= 200; seq++ {
		u.push(seq, packet.UnencryptedPacket, "injected")
	}

	// Nothing has been received after 100, so nothing is reported as missing yet
	u.recv.Tick(2_000_000)
	require.Equal(t, uint32(101), u.ack)
	require.Empty(t, u.naks)
	require.Equal(t, uint64(100), u.stats().PktRecvUndecrypt)
	require.Equal(t, uint64(101), u.stats().PktRecv)

	// The next packet reveals the gap. As in libsrt, the packets arrived, so they are not counted as loss.
	u.push(201, packet.EvenKeyEncrypted, "b")
	require.Equal(t, [][]uint32{{101, 200}}, u.naks)
	require.Equal(t, uint64(0), u.stats().PktRecvLoss)
}
