package tontransport

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/adnl/dht"
	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-storage-provider/pkg/transport"
)

// A restarted provider may never answer a key it saw before its handler was ready; one move per
// rekeyPause leaves at most two of three keys stuck. The pause is an estimate.
const (
	poolSize   = 3
	rekeyPause = 60 * time.Second
)

// Same thresholds transport.Client uses to drop a stuck connection.
const (
	ratesStuckAfter   = 3 * time.Second
	storageStuckAfter = 5 * time.Second
)

type providerGen struct {
	gen       uint32
	rekeyedAt time.Time
	moved     bool
}

// ProviderTransport holds DHT + ADNL resources used by transport.Client (GetStorageRates, etc.).
// It must not share its ADNL UDP port with another process on the same host.
type ProviderTransport struct {
	dhtGateway *adnl.Gateway
	gateways   []*adnl.Gateway
	clients    []*transport.Client

	mx         sync.Mutex
	providers  map[string]*providerGen
	rekeyPause time.Duration

	startOnce sync.Once
	closeOnce sync.Once
	startErr  error

	tonConfigURL string
	adnlPort     string
	logger       *slog.Logger
}

// NewProviderTransport configures transport; call Start before using it.
func NewProviderTransport(tonConfigURL, adnlPort string, logger *slog.Logger) *ProviderTransport {
	return &ProviderTransport{
		providers:    map[string]*providerGen{},
		rekeyPause:   rekeyPause,
		tonConfigURL: tonConfigURL,
		adnlPort:     adnlPort,
		logger:       logger,
	}
}

// Start loads TON lite config, binds UDP, and wires DHT + provider transport clients.
func (p *ProviderTransport) Start(ctx context.Context) error {
	p.startOnce.Do(func() {
		p.startErr = p.startLocked(ctx)
	})
	return p.startErr
}

func (p *ProviderTransport) startLocked(ctx context.Context) error {
	lsCfg, err := liteclient.GetConfigFromUrl(ctx, p.tonConfigURL)
	if err != nil {
		return fmt.Errorf("get liteclient config: %w", err)
	}

	_, dhtAdnlKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		return fmt.Errorf("generate DHT ADNL key: %w", err)
	}

	dl, err := adnl.DefaultListener("0.0.0.0:" + p.adnlPort)
	if err != nil {
		return fmt.Errorf("create ADNL listener: %w", err)
	}

	netMgr := adnl.NewMultiNetReader(dl)

	dhtGate := adnl.NewGatewayWithNetManager(dhtAdnlKey, netMgr)
	if err = dhtGate.StartClient(); err != nil {
		return fmt.Errorf("start DHT gateway: %w", err)
	}
	p.dhtGateway = dhtGate

	dc, err := dht.NewClientFromConfig(dhtGate, lsCfg)
	if err != nil {
		_ = dhtGate.Close()
		p.dhtGateway = nil
		return fmt.Errorf("create DHT client: %w", err)
	}

	if err = p.startPool(netMgr, dc); err != nil {
		_ = p.Close()
		return err
	}
	return nil
}

func (p *ProviderTransport) startPool(netMgr adnl.NetManager, dc transport.DHT) error {
	for i := 0; i < poolSize; i++ {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			return fmt.Errorf("generate provider ADNL key: %w", err)
		}
		gate := adnl.NewGatewayWithNetManager(key, netMgr)
		if err = gate.StartClient(); err != nil {
			return fmt.Errorf("start provider ADNL gateway: %w", err)
		}
		p.gateways = append(p.gateways, gate)
		p.clients = append(p.clients, transport.NewClient(gate, dc))
	}
	return nil
}

func (p *ProviderTransport) GetStorageRates(ctx context.Context, provider []byte, size uint64) (*transport.StorageRatesResponse, error) {
	gen, client := p.client(provider)
	t0 := time.Now()
	res, err := client.GetStorageRates(ctx, provider, size)
	if err == nil {
		p.answered(provider, gen)
	} else if time.Since(t0) > ratesStuckAfter {
		p.rekey(provider, gen)
	}
	return res, err
}

func (p *ProviderTransport) RequestStorageInfo(ctx context.Context, provider []byte, contractAddr *address.Address, byteToProof uint64) (*transport.StorageResponse, error) {
	gen, client := p.client(provider)
	t0 := time.Now()
	res, err := client.RequestStorageInfo(ctx, provider, contractAddr, byteToProof)
	if err == nil {
		p.answered(provider, gen)
	} else if time.Since(t0) > storageStuckAfter {
		p.rekey(provider, gen)
	}
	return res, err
}

func (p *ProviderTransport) client(provider []byte) (uint32, *transport.Client) {
	p.mx.Lock()
	defer p.mx.Unlock()

	var gen uint32
	if k := p.providers[string(provider)]; k != nil {
		gen = k.gen
	}
	return gen, p.clients[gen%poolSize]
}

// Compare generations, not key indexes: an index repeats after a full turn.
func (p *ProviderTransport) rekey(provider []byte, gen uint32) {
	p.mx.Lock()
	defer p.mx.Unlock()

	k := p.providers[string(provider)]
	if k == nil {
		k = &providerGen{}
		p.providers[string(provider)] = k
	}
	if k.gen != gen || time.Since(k.rekeyedAt) <= p.rekeyPause {
		return
	}
	k.gen++
	k.rekeyedAt = time.Now()
	k.moved = true
}

func (p *ProviderTransport) answered(provider []byte, gen uint32) {
	p.mx.Lock()
	k := p.providers[string(provider)]
	moved := k != nil && k.gen == gen && k.moved
	if moved {
		k.moved = false
	}
	p.mx.Unlock()

	if moved {
		p.logger.Info("provider answered on a new ADNL key", "provider_pubkey", hex.EncodeToString(provider), "gen", gen)
	}
}

// Close stops gateways and releases the UDP listener.
func (p *ProviderTransport) Close() error {
	var firstErr error
	p.closeOnce.Do(func() {
		for _, gate := range p.gateways {
			if err := gate.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		p.gateways = nil
		if p.dhtGateway != nil {
			if err := p.dhtGateway.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			p.dhtGateway = nil
		}
	})
	return firstErr
}
