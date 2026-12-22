package tontransport

import (
	"context"
	"crypto/ed25519"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/adnl/address"
	"github.com/xssnick/tonutils-go/adnl/dht"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/adnl/rldp"
	"github.com/xssnick/tonutils-go/tl"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"
)

type stubDHT struct {
	record []byte
	addr   *address.List
	key    ed25519.PublicKey
}

func (d *stubDHT) FindValue(context.Context, *dht.Key, ...*dht.Continuation) (*dht.Value, *dht.Continuation, error) {
	return &dht.Value{Data: d.record}, nil, nil
}

func (d *stubDHT) FindAddresses(context.Context, []byte) (*address.List, ed25519.PublicKey, error) {
	return d.addr, d.key, nil
}

func bootstrapPeer(p adnl.Peer) error {
	rl := rldp.NewClientV2(p)
	rl.SetOnQuery(func(transfer []byte, q *rldp.Query) error {
		if _, ok := q.Data.(transport.StorageRatesRequest); !ok {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return rl.SendAnswer(ctx, q.MaxAnswerSize, q.Timeout, q.ID, transfer, &transport.StorageRatesResponse{
			Available: true, RatePerMBDay: []byte{1}, MinBounty: []byte{1}, SpaceAvailableMB: 1, MinSpan: 1, MaxSpan: 2,
		})
	})
	return nil
}

type testProvider struct {
	key  ed25519.PrivateKey
	pub  []byte
	port int
	dht  *stubDHT
	conn net.PacketConn
}

func newTestProvider(t *testing.T) *testProvider {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port

	_, adnlKey, _ := ed25519.GenerateKey(nil)
	pub, _, _ := ed25519.GenerateKey(nil)
	adnlID, _ := tl.Hash(keys.PublicKeyED25519{Key: adnlKey.Public().(ed25519.PublicKey)})
	rec, _ := tl.Serialize(transport.ProviderDHTRecord{ADNLAddr: adnlID}, true)
	a, _ := address.NewAddress(net.IPv4(127, 0, 0, 1).To4(), int32(port))
	return &testProvider{
		key:  adnlKey,
		pub:  pub,
		port: port,
		dht:  &stubDHT{record: rec, addr: &address.List{Addresses: []address.Address{a}}, key: adnlKey.Public().(ed25519.PublicKey)},
		conn: c,
	}
}

func (tp *testProvider) start(t *testing.T) *adnl.Gateway {
	t.Helper()
	// Reuse the bound socket: a port closed and bound again can be taken by a parallel test.
	g := adnl.NewGatewayWithNetManager(tp.key, adnl.NewSingleNetReader(func(string) (net.PacketConn, error) {
		return tp.conn, nil
	}))
	if err := g.StartServer("127.0.0.1:" + strconv.Itoa(tp.port)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func newTestTransport(t *testing.T, pause time.Duration, dc transport.DHT) *ProviderTransport {
	t.Helper()
	dl, err := adnl.DefaultListener("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	netMgr := adnl.NewMultiNetReader(dl)
	_, dhtKey, _ := ed25519.GenerateKey(nil)
	p := NewProviderTransport("", "", slog.New(slog.DiscardHandler))
	p.rekeyPause = pause
	p.dhtGateway = adnl.NewGatewayWithNetManager(dhtKey, netMgr)
	if err = p.dhtGateway.StartClient(); err != nil {
		t.Fatal(err)
	}
	if err = p.startPool(netMgr, dc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func (p *ProviderTransport) genOf(provider []byte) uint32 {
	gen, _ := p.client(provider)
	return gen
}

func (p *ProviderTransport) movedOf(provider []byte) bool {
	p.mx.Lock()
	defer p.mx.Unlock()
	k := p.providers[string(provider)]
	return k != nil && k.moved
}

func ask(t *testing.T, p *ProviderTransport, provider []byte, timeout time.Duration, step string) bool {
	t.Helper()
	gen := p.genOf(provider)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	t0 := time.Now()
	_, err := p.GetStorageRates(ctx, provider, 1)
	t.Logf("%-16s gen %d key %d  %5d ms  err=%v", step, gen, int(gen)%len(p.clients), time.Since(t0).Milliseconds(), err)
	return err == nil
}

func TestTwoHitsInWindow(t *testing.T) {
	t.Parallel()
	tp := newTestProvider(t)
	p := newTestTransport(t, 0, tp.dht)
	g := tp.start(t)

	var wg sync.WaitGroup
	for _, to := range []time.Duration{3500 * time.Millisecond, 4500 * time.Millisecond} {
		wg.Add(1)
		go func(to time.Duration) {
			defer wg.Done()
			ask(t, p, tp.pub, to, "window, pair")
		}(to)
	}
	wg.Wait()
	if gen := p.genOf(tp.pub); gen != 1 {
		t.Fatalf("generation after the parallel pair = %d, want 1", gen)
	}
	ask(t, p, tp.pub, 3500*time.Millisecond, "window, next key")
	g.SetConnectionHandler(bootstrapPeer)
	if !p.movedOf(tp.pub) {
		t.Fatal("moved is not set after the key change")
	}

	ok := 0
	for i := 1; i <= 4; i++ {
		if ask(t, p, tp.pub, 3500*time.Millisecond, "after, try "+strconv.Itoa(i)) {
			ok++
			if p.movedOf(tp.pub) {
				t.Fatal("moved is still set after an answer")
			}
		}
		time.Sleep(time.Second)
	}
	if ok != 4 {
		t.Fatalf("answers after the window = %d of 4, want 4", ok)
	}
}

func TestPauseLimitsBurntKeys(t *testing.T) {
	t.Parallel()
	tp := newTestProvider(t)
	p := newTestTransport(t, 10*time.Second, tp.dht)
	g := tp.start(t)

	for i := 1; i <= 3; i++ {
		ask(t, p, tp.pub, 3500*time.Millisecond, "window, req "+strconv.Itoa(i))
		time.Sleep(time.Second)
	}
	if gen := p.genOf(tp.pub); gen != 1 {
		t.Fatalf("generation after the window = %d, want 1", gen)
	}
	g.SetConnectionHandler(bootstrapPeer)

	firstOK := 0
	for i := 1; i <= 3 && firstOK == 0; i++ {
		if ask(t, p, tp.pub, 3500*time.Millisecond, "after, try "+strconv.Itoa(i)) {
			firstOK = i
		}
		time.Sleep(time.Second)
	}
	if firstOK == 0 {
		t.Fatal("no answer in three tries after the window")
	}
	if gen := p.genOf(tp.pub); gen != 2 {
		t.Fatalf("generation at the first answer = %d, want 2", gen)
	}
}
