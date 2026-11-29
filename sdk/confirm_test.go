package p2p

import (
	"net"
	"testing"

	"p2p/core/protocol"
)

func confirmFixture(t *testing.T) (*Session, net.IP) {
	t.Helper()
	id, err := protocol.ParsePeerID("00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("ParsePeerID: %v", err)
	}
	vip := net.ParseIP("10.9.0.1").To4()
	s := &Session{peers: map[string]*remote{
		id.String(): {id: id, vip: vip, connected: true},
	}}
	return s, vip
}

// 用户的数据帧不能被当成确认帧吃掉——否则任何以 NUL 开头的内容都会失踪。
func TestUserPayloadIsNotAConfirmation(t *testing.T) {
	s, vip := confirmFixture(t)
	if s.handleConfirm(vip, []byte("hello")) {
		t.Fatal("a plain payload was consumed as a confirmation frame")
	}
	for _, r := range s.peers {
		if r.confirmed {
			t.Fatal("a plain payload marked the peer confirmed")
		}
	}
}

// 只有真正从数据面到达、且在 mesh 解包之后仍以标记开头的一帧才算双向确认：
// 这是两台设备显示同一个状态的依据。
func TestADataPlaneFrameConfirmsThePeer(t *testing.T) {
	s, vip := confirmFixture(t)
	if !s.handleConfirm(vip, []byte(confirmTag+"!")) {
		t.Fatal("confirmation frame not recognised")
	}
	m := s.memberList()
	if len(m) != 1 || !m[0].Confirmed {
		t.Fatalf("member list does not carry the confirmation: %+v", m)
	}
}

// 认得出是确认帧就必须吞掉，哪怕这个 VIP 还没登记（否则会漏到聊天消息里）。
func TestConfirmationFromAnUnknownPeerIsStillSwallowed(t *testing.T) {
	s, _ := confirmFixture(t)
	if !s.handleConfirm(net.ParseIP("10.9.0.9").To4(), []byte(confirmTag+"?")) {
		t.Fatal("confirmation from an unknown VIP leaked into the data path")
	}
}

// 首个请求只回一次、重复请求不重置状态：空转链路不能变成确认风暴。
func TestRepeatedRequestsDoNotResetTheState(t *testing.T) {
	s, vip := confirmFixture(t)
	if !s.handleConfirm(vip, []byte(confirmTag+"?")) {
		t.Fatal("request frame not recognised")
	}
	for _, r := range s.peers {
		if !r.confirmed {
			t.Fatal("request did not mark the peer confirmed")
		}
		r.confirmed = false // 模拟对端又发了一次请求
	}
	_ = s.handleConfirm(vip, []byte(confirmTag+"?"))
	for _, r := range s.peers {
		if !r.confirmed {
			t.Fatal("second request must still mark the peer")
		}
	}
}