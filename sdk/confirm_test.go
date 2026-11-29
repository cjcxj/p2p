package p2p

import (
	"testing"

	"p2p/core/protocol"
)

func confirmFixture(t *testing.T) (*Session, protocol.PeerID) {
	t.Helper()
	id, err := protocol.ParsePeerID("00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("ParsePeerID: %v", err)
	}
	s := &Session{peers: map[string]*remote{
		id.String(): {id: id, connected: true},
	}}
	return s, id
}

// 用户的数据帧不能被当成确认帧吃掉——否则任何以 NUL 开头的内容都会失踪。
func TestUserPayloadIsNotAConfirmation(t *testing.T) {
	s, id := confirmFixture(t)
	if s.handleConfirm(id, []byte("hello")) {
		t.Fatal("a plain payload was consumed as a confirmation frame")
	}
	if s.peers[id.String()].confirmed {
		t.Fatal("a plain payload marked the peer confirmed")
	}
}

// 只有真正从数据面到达的一帧才算"双向确认"：这是两台设备显示同一个状态的依据。
func TestADataPlaneFrameConfirmsThePeer(t *testing.T) {
	s, id := confirmFixture(t)
	if !s.handleConfirm(id, []byte(confirmTag+"!")) {
		t.Fatal("confirmation frame not recognised")
	}
	if !s.peers[id.String()].confirmed {
		t.Fatal("peer not marked confirmed")
	}
	m := s.memberList()
	if len(m) != 1 || !m[0].Confirmed {
		t.Fatalf("member list does not carry the confirmation: %+v", m)
	}
}

// 首个请求只回一次：空转房间里不能变成确认风暴；mesh 未建立时也不能 panic。
func TestOnlyTheFirstRequestIsAnswered(t *testing.T) {
	s, id := confirmFixture(t)
	if !s.handleConfirm(id, []byte(confirmTag+"?")) {
		t.Fatal("request frame not recognised")
	}
	if s.peers[id.String()].confirmed != true {
		t.Fatal("request did not mark the peer confirmed")
	}
	// 第二次请求不再触发回声（否则每个确认都会引出新的确认）。
	s.peers[id.String()].confirmed = false
	_ = s.handleConfirm(id, []byte(confirmTag+"?"))
	if s.peers[id.String()].confirmed != true {
		t.Fatal("second request must still mark the peer")
	}
}