package workergateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

var tunnelSessionKeyTTL = 20 * time.Minute
var tunnelStreamTTL = 20 * time.Minute

var tunnelOutputTestHook func()

const (
	tunnelKeyPrefix     = "yumme:tunnel:key:"
	tunnelC2WPrefix     = "yumme:tunnel:c2w:"
	tunnelW2CPrefix     = "yumme:tunnel:w2c:"
	tunnelOpenChannelPx = "yumme:tunnel:open:"

	tunnelStreamBlock      = 1 * time.Second
	tunnelRedisOpTimeout   = 5 * time.Second
	tunnelSubscribeTimeout = 5 * time.Second
	tunnelMaxRelaySessions = 256
	tunnelStreamMaxEntries = 1024
	tunnelStreamMaxBytes   = 4 << 20

	tunnelDirC2W uint8 = tunnelproto.DirectionClientToWorker
	tunnelDirW2C uint8 = tunnelproto.DirectionWorkerToClient

	tunnelKindOpen   = "OPEN"
	tunnelKindFrame  = "FRAME"
	tunnelKindClose  = "CLOSE"
	tunnelKindOpened = "OPENED"
	tunnelKindClosed = "CLOSED"
	tunnelKindError  = "ERROR"
)

// ErrTunnelKeyProtectorRequired is returned when a multi-replica Redis tunnel
// relay is attempted without a configured SessionKeyProtector.
var ErrTunnelKeyProtectorRequired = errors.New("workergateway: tunnel session key protector is required for Redis relay")

// ErrTunnelRelayIntegrity is returned when a relayed tunnel stream entry fails
// AES-256-GCM authentication, key lookup, or strict monotonic sequence checks.
var ErrTunnelRelayIntegrity = errors.New("workergateway: tunnel relay integrity check failed")

// SessionKeyProtector encrypts and decrypts per-session 32-byte tunnel keys
// before storing them in Redis (typically backed by security.SecretBox).
type SessionKeyProtector interface {
	EncryptKey(plaintext []byte, sessionID string) ([]byte, error)
	DecryptKey(ciphertext []byte, sessionID string) ([]byte, error)
}

type secretBoxKeyProtector struct {
	box *security.SecretBox
}

// SecretBoxKeyProtector adapts a security.SecretBox as a SessionKeyProtector.
func SecretBoxKeyProtector(box *security.SecretBox) SessionKeyProtector {
	if box == nil {
		return nil
	}
	return secretBoxKeyProtector{box: box}
}

func (p secretBoxKeyProtector) EncryptKey(plaintext []byte, sessionID string) ([]byte, error) {
	return p.box.Encrypt(plaintext, "tunnel-session-key:"+sessionID)
}

func (p secretBoxKeyProtector) DecryptKey(ciphertext []byte, sessionID string) ([]byte, error) {
	return p.box.Decrypt(ciphertext, "tunnel-session-key:"+sessionID)
}

func tunnelSessionKeyRedisKey(sessionID string) string { return tunnelKeyPrefix + sessionID }
func tunnelC2WStreamKey(sessionID string) string       { return tunnelC2WPrefix + sessionID }
func tunnelW2CStreamKey(sessionID string) string       { return tunnelW2CPrefix + sessionID }
func tunnelOpenChannel(clusterID string) string        { return tunnelOpenChannelPx + clusterID }

// tunnelStates attaches tunnel relay state per *Gateway without requiring
// edits to gateway.go or types.go.
var tunnelStates sync.Map // map[*Gateway]*gatewayTunnelState

type gatewayTunnelState struct {
	mu            sync.Mutex
	protector     SessionKeyProtector
	onOutput      func(*platformv1.WorkerTunnelOutput) error
	clientRelays  map[string]*remoteTunnelClient
	workerRelays  map[string]*remoteTunnelWorker
	consumerStops map[string]*tunnelConsumer
}

type tunnelConsumer struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type remoteTunnelClient struct {
	mu        sync.Mutex
	clusterID string
	sessionID string
	cipher    *tunnelRelayCipher
	cancel    context.CancelFunc
	closed    bool
}

type remoteTunnelWorker struct {
	mu                 sync.Mutex
	clusterID          string
	sessionID          string
	cipher             *tunnelRelayCipher
	session            *session
	cancel             context.CancelFunc
	closed             bool
	terminalOutputSent bool
}

func getTunnelState(g *Gateway) *gatewayTunnelState {
	if existing, ok := tunnelStates.Load(g); ok {
		return existing.(*gatewayTunnelState)
	}
	created := &gatewayTunnelState{
		clientRelays:  make(map[string]*remoteTunnelClient),
		workerRelays:  make(map[string]*remoteTunnelWorker),
		consumerStops: make(map[string]*tunnelConsumer),
	}
	actual, _ := tunnelStates.LoadOrStore(g, created)
	return actual.(*gatewayTunnelState)
}

// SetTunnelKeyProtector installs the protector used to wrap per-session tunnel
// keys in Redis. Multi-replica relay fails closed if unset.
func (g *Gateway) SetTunnelKeyProtector(p SessionKeyProtector) {
	st := getTunnelState(g)
	st.mu.Lock()
	st.protector = p
	st.mu.Unlock()
}

func (g *Gateway) hasTunnelKeyProtector() bool {
	st := getTunnelState(g)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.protector != nil
}

// SetTunnelOutputHandler registers the callback that receives tunnel outputs
// destined for the local control-plane tunnel broker.
func (g *Gateway) SetTunnelOutputHandler(fn func(*platformv1.WorkerTunnelOutput) error) {
	st := getTunnelState(g)
	st.mu.Lock()
	st.onOutput = fn
	st.mu.Unlock()
}

// TunnelTransport returns an adapter matching tunnel.TunnelTransport.
func (g *Gateway) TunnelTransport() *GatewayTunnelTransport {
	return &GatewayTunnelTransport{gateway: g}
}

// GatewayTunnelTransport adapts *Gateway to tunnel.TunnelTransport.
type GatewayTunnelTransport struct {
	gateway *Gateway
}

func (t *GatewayTunnelTransport) Open(ctx context.Context, clusterID string, cmd *platformv1.WorkerTunnelCommand) error {
	return t.gateway.OpenTunnel(ctx, clusterID, cmd)
}

func (t *GatewayTunnelTransport) SendFrame(ctx context.Context, clusterID, sessionID string, frame []byte) error {
	return t.gateway.SendTunnelFrame(ctx, clusterID, sessionID, frame)
}

func (t *GatewayTunnelTransport) Close(ctx context.Context, clusterID, sessionID string) error {
	return t.gateway.CloseTunnel(ctx, clusterID, sessionID)
}

// OpenTunnel opens a tunnel session on clusterID. When the worker stream is
// attached locally it sends directly in-process; otherwise, if Redis is
// configured, it creates a fresh session-encrypted Redis Streams relay.
func (g *Gateway) OpenTunnel(ctx context.Context, clusterID string, cmd *platformv1.WorkerTunnelCommand) error {
	if cmd == nil || cmd.SessionId == "" || cmd.Kind != tunnelKindOpen {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	s := g.sessions[clusterID]
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return workerprotocol.ErrIdentity
	}
	if s != nil {
		return g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
			Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: cmd},
		})
	}
	if g.config.Redis == nil {
		return workerprotocol.ErrIdentity
	}
	return g.openRemoteTunnel(ctx, clusterID, cmd)
}

// SendTunnelFrame sends one ordered tunnelproto frame onto the session.
func (g *Gateway) SendTunnelFrame(ctx context.Context, clusterID, sessionID string, frame []byte) error {
	if sessionID == "" {
		return workerprotocol.ErrProtocol
	}
	cmd := &platformv1.WorkerTunnelCommand{
		SessionId: sessionID,
		Kind:      tunnelKindFrame,
		Frame:     frame,
	}
	g.mu.Lock()
	s := g.sessions[clusterID]
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return workerprotocol.ErrIdentity
	}
	// Check active remote relay BEFORE local sessions so a session opened over
	// Redis Relay never splits mid-stream if the worker reconnects locally.
	if g.hasClientRelay(sessionID) {
		return g.sendRemoteTunnelCommand(ctx, sessionID, cmd)
	}
	if s != nil {
		return g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
			Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: cmd},
		})
	}
	if g.config.Redis == nil {
		return workerprotocol.ErrIdentity
	}
	return g.sendRemoteTunnelCommand(ctx, sessionID, cmd)
}

// CloseTunnel sends CLOSE for sessionID and cleans up any remote relay state.
func (g *Gateway) CloseTunnel(ctx context.Context, clusterID, sessionID string) error {
	if sessionID == "" {
		return workerprotocol.ErrProtocol
	}
	cmd := &platformv1.WorkerTunnelCommand{
		SessionId: sessionID,
		Kind:      tunnelKindClose,
	}
	g.mu.Lock()
	s := g.sessions[clusterID]
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return workerprotocol.ErrIdentity
	}
	// Check active remote relay BEFORE local sessions so CLOSE follows the
	// same Redis Stream path as OPEN and FRAME.
	if g.hasClientRelay(sessionID) {
		err := g.sendRemoteTunnelCommand(ctx, sessionID, cmd)
		g.teardownClientRelay(sessionID, false)
		opCtx, cancel := context.WithTimeout(context.Background(), tunnelRedisOpTimeout)
		defer cancel()
		key := tunnelW2CStreamKey(sessionID)
		_ = g.config.Redis.Del(opCtx, key, key+":bytes").Err()
		return err
	}
	if s != nil {
		return g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
			Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: cmd},
		})
	}
	if g.config.Redis == nil {
		return workerprotocol.ErrIdentity
	}
	return g.sendRemoteTunnelCommand(ctx, sessionID, cmd)
}

func (g *Gateway) hasClientRelay(sessionID string) bool {
	if g.config.Redis == nil {
		return false
	}
	st := getTunnelState(g)
	st.mu.Lock()
	r := st.clientRelays[sessionID]
	st.mu.Unlock()
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed
}

// HandleTunnelOutput routes one WorkerTunnelOutput from a local worker stream:
// remote relay sessions are encrypted and appended to the Redis output stream;
// local sessions are delivered to the registered output callback.
func (g *Gateway) HandleTunnelOutput(out *platformv1.WorkerTunnelOutput) error {
	if out == nil || out.SessionId == "" {
		return nil
	}
	st := getTunnelState(g)
	st.mu.Lock()
	workerRelay := st.workerRelays[out.SessionId]
	onOutput := st.onOutput
	st.mu.Unlock()

	if workerRelay != nil {
		if tunnelOutputTestHook != nil {
			tunnelOutputTestHook()
		}
		workerRelay.mu.Lock()
		if workerRelay.closed {
			workerRelay.mu.Unlock()
			return nil
		}
		payload, err := proto.Marshal(out)
		if err != nil {
			workerRelay.mu.Unlock()
			return err
		}
		err = g.xaddEncrypted(context.Background(), tunnelW2CStreamKey(out.SessionId), workerRelay.cipher, tunnelDirW2C, payload)
		workerRelay.mu.Unlock()
		if err != nil {
			g.report(err)
			_ = g.enqueueNonFatal(workerRelay.session, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: &platformv1.WorkerTunnelCommand{SessionId: out.SessionId, Kind: tunnelKindClose}}})
			g.teardownWorkerRelay(out.SessionId)
			g.deleteTunnelKeys(out.SessionId)
			return nil
		}
		if out.Kind == tunnelKindClosed || out.Kind == tunnelKindError {
			workerRelay.mu.Lock()
			workerRelay.terminalOutputSent = true
			workerRelay.mu.Unlock()
			g.teardownWorkerRelay(out.SessionId)
		}
		return err
	}
	if onOutput != nil {
		return onOutput(out)
	}
	return nil
}

// StartTunnelRelayConsumer subscribes this worker-owning replica to
// yumme:tunnel:open:<clusterID> and waits until the subscription is active.
// It stops automatically when ctx is cancelled.
func (g *Gateway) StartTunnelRelayConsumer(ctx context.Context, clusterID string) error {
	if g.config.Redis == nil {
		return nil
	}
	if clusterID == "" {
		return workerprotocol.ErrProtocol
	}
	st := getTunnelState(g)
	st.mu.Lock()
	if st.protector == nil {
		st.mu.Unlock()
		return ErrTunnelKeyProtectorRequired
	}
	if old := st.consumerStops[clusterID]; old != nil && old.ctx.Err() == nil {
		st.mu.Unlock()
		return nil
	}
	subCtx, cancel := context.WithCancel(ctx)
	consumer := &tunnelConsumer{ctx: subCtx, cancel: cancel}
	st.consumerStops[clusterID] = consumer
	st.mu.Unlock()
	cleanup := func() {
		cancel()
		st.mu.Lock()
		if st.consumerStops[clusterID] == consumer {
			delete(st.consumerStops, clusterID)
		}
		st.mu.Unlock()
	}
	var stopRelay func() bool
	if g.relay != nil {
		stopRelay = context.AfterFunc(g.relay.ctx, cancel)
	} else {
		stopRelay = func() bool { return false }
	}
	subscribe := func() (*goredis.PubSub, <-chan *goredis.Message, error) {
		confirmCtx, done := context.WithTimeout(subCtx, tunnelSubscribeTimeout)
		defer done()
		pubsub := g.config.Redis.Subscribe(confirmCtx, tunnelOpenChannel(clusterID))
		if _, err := pubsub.Receive(confirmCtx); err != nil {
			_ = pubsub.Close()
			return nil, nil, err
		}
		return pubsub, pubsub.Channel(), nil
	}
	pubsub, messages, err := subscribe()
	if err != nil {
		stopRelay()
		cleanup()
		return err
	}
	run := func() {
		defer stopRelay()
		defer cleanup()
		g.runTunnelRelayConsumer(subCtx, clusterID, pubsub, messages, subscribe)
	}
	if g.relay != nil {
		if !g.relay.track(run) {
			_ = pubsub.Close()
			stopRelay()
			cleanup()
			return workerprotocol.ErrIdentity
		}
	} else {
		go run()
	}
	return nil
}

func (g *Gateway) runTunnelRelayConsumer(ctx context.Context, clusterID string, pubsub *goredis.PubSub, messages <-chan *goredis.Message, subscribe func() (*goredis.PubSub, <-chan *goredis.Message, error)) {
	var workers sync.WaitGroup
	defer workers.Wait()
	defer func() {
		if pubsub != nil {
			_ = pubsub.Close()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-messages:
			if !ok {
				_ = pubsub.Close()
				pubsub = nil
				for {
					if !waitRelayBackoff(ctx, time.Second) {
						return
					}
					nextPubsub, nextMessages, err := subscribe()
					if err == nil {
						pubsub, messages = nextPubsub, nextMessages
						break
					}
					if ctx.Err() == nil {
						g.report(err)
					}
				}
				continue
			}
			if msg.Payload != "" {
				workers.Add(1)
				go func(id string) { defer workers.Done(); g.serveRemoteTunnelWorker(ctx, clusterID, id) }(msg.Payload)
			}
		}
	}
}

func (g *Gateway) openRemoteTunnel(ctx context.Context, clusterID string, cmd *platformv1.WorkerTunnelCommand) error {
	st := getTunnelState(g)
	st.mu.Lock()
	protector := st.protector
	relayCount := len(st.clientRelays)
	st.mu.Unlock()

	if protector == nil {
		return ErrTunnelKeyProtectorRequired
	}
	if relayCount >= tunnelMaxRelaySessions {
		return workerprotocol.ErrSpoolFull
	}

	sessionKey, err := tunnelproto.GenerateSessionKey()
	if err != nil {
		return err
	}
	encryptedKey, err := protector.EncryptKey(sessionKey, cmd.SessionId)
	if err != nil {
		return fmt.Errorf("encrypt tunnel session key: %w", err)
	}
	relayCipher, err := newTunnelRelayCipher(cmd.SessionId, sessionKey)
	if err != nil {
		return err
	}

	opCtx, cancelOp := context.WithTimeout(ctx, tunnelRedisOpTimeout)
	err = g.config.Redis.Set(opCtx, tunnelSessionKeyRedisKey(cmd.SessionId), base64.StdEncoding.EncodeToString(encryptedKey), tunnelSessionKeyTTL).Err()
	cancelOp()
	if err != nil {
		return err
	}

	payload, err := proto.Marshal(cmd)
	if err != nil {
		g.deleteTunnelKeys(cmd.SessionId)
		return err
	}
	if err := g.xaddEncrypted(ctx, tunnelC2WStreamKey(cmd.SessionId), relayCipher, tunnelDirC2W, payload); err != nil {
		g.deleteTunnelKeys(cmd.SessionId)
		return err
	}

	loopCtx, loopCancel := context.WithCancel(context.Background())
	clientRelay := &remoteTunnelClient{
		clusterID: clusterID,
		sessionID: cmd.SessionId,
		cipher:    relayCipher,
		cancel:    loopCancel,
	}
	st.mu.Lock()
	st.clientRelays[cmd.SessionId] = clientRelay
	st.mu.Unlock()

	go g.consumeRemoteTunnelOutput(loopCtx, clientRelay)

	pubCtx, cancelPub := context.WithTimeout(ctx, tunnelRedisOpTimeout)
	receivers, err := g.config.Redis.Publish(pubCtx, tunnelOpenChannel(clusterID), cmd.SessionId).Result()
	cancelPub()
	if err != nil {
		g.teardownClientRelay(cmd.SessionId, true)
		return err
	}
	if receivers == 0 {
		g.teardownClientRelay(cmd.SessionId, true)
		return workerprotocol.ErrIdentity
	}
	return nil
}

func (g *Gateway) sendRemoteTunnelCommand(ctx context.Context, sessionID string, cmd *platformv1.WorkerTunnelCommand) error {
	st := getTunnelState(g)
	st.mu.Lock()
	clientRelay := st.clientRelays[sessionID]
	st.mu.Unlock()
	if clientRelay == nil {
		return workerprotocol.ErrIdentity
	}
	clientRelay.mu.Lock()
	if clientRelay.closed {
		clientRelay.mu.Unlock()
		return workerprotocol.ErrIdentity
	}
	payload, err := proto.Marshal(cmd)
	if err == nil {
		err = g.xaddEncrypted(ctx, tunnelC2WStreamKey(sessionID), clientRelay.cipher, tunnelDirC2W, payload)
	}
	clientRelay.mu.Unlock()
	if err != nil {
		g.teardownClientRelay(sessionID, true)
	}
	return err
}

func (g *Gateway) consumeRemoteTunnelOutput(ctx context.Context, clientRelay *remoteTunnelClient) {
	streamKey := tunnelW2CStreamKey(clientRelay.sessionID)
	lastID := "0-0"
	defer g.teardownClientRelay(clientRelay.sessionID, false)

	for {
		if ctx.Err() != nil {
			return
		}
		res, err := g.config.Redis.XRead(ctx, &goredis.XReadArgs{
			Streams: []string{streamKey, lastID},
			Count:   16,
			Block:   tunnelStreamBlock,
		}).Result()
		if err != nil {
			if errors.Is(err, goredis.Nil) {
				if exists, existsErr := g.config.Redis.Exists(ctx, tunnelSessionKeyRedisKey(clientRelay.sessionID)).Result(); existsErr == nil && exists == 0 {
					g.emitTunnelError(clientRelay.sessionID, "RELAY_ERROR", "tunnel relay session ended")
					g.deleteTunnelKeys(clientRelay.sessionID)
					return
				}
				continue
			}
			if ctx.Err() != nil {
				return
			}
			g.report(err)
			g.emitTunnelError(clientRelay.sessionID, "RELAY_ERROR", "tunnel relay stream error")
			return
		}
		for _, stream := range res {
			for _, msg := range stream.Messages {
				lastID = msg.ID
				plain, decErr := clientRelay.cipher.decryptEntry(tunnelDirW2C, msg.Values)
				if decErr != nil {
					g.report(decErr)
					g.deleteTunnelKeys(clientRelay.sessionID)
					g.emitTunnelError(clientRelay.sessionID, "INTEGRITY_ERROR", "tunnel relay integrity verification failed")
					return
				}
				var out platformv1.WorkerTunnelOutput
				if err := proto.Unmarshal(plain, &out); err != nil || out.SessionId != clientRelay.sessionID {
					g.deleteTunnelKeys(clientRelay.sessionID)
					g.emitTunnelError(clientRelay.sessionID, "PROTOCOL_ERROR", "invalid tunnel relay payload")
					return
				}
				st := getTunnelState(g)
				st.mu.Lock()
				onOutput := st.onOutput
				st.mu.Unlock()
				if onOutput != nil {
					if err := onOutput(&out); err != nil {
						g.report(err)
						g.deleteTunnelKeys(clientRelay.sessionID)
						return
					}
				}
				if err := g.xdelTunnelEntry(ctx, streamKey, msg.ID); err != nil {
					g.report(err)
					g.deleteTunnelKeys(clientRelay.sessionID)
					return
				}
				if out.Kind == tunnelKindClosed || out.Kind == tunnelKindError {
					g.deleteTunnelKeys(clientRelay.sessionID)
					return
				}
			}
		}
	}
}

func (g *Gateway) serveRemoteTunnelWorker(parent context.Context, clusterID, sessionID string) {
	st := getTunnelState(g)
	st.mu.Lock()
	protector := st.protector
	if _, exists := st.workerRelays[sessionID]; exists {
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()

	if protector == nil {
		return
	}
	g.mu.Lock()
	s := g.sessions[clusterID]
	g.mu.Unlock()
	if s == nil {
		return
	}

	opCtx, cancelOp := context.WithTimeout(parent, tunnelRedisOpTimeout)
	encodedKey, err := g.config.Redis.Get(opCtx, tunnelSessionKeyRedisKey(sessionID)).Result()
	cancelOp()
	if err != nil {
		return
	}
	encryptedKey, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil {
		g.deleteTunnelKeys(sessionID)
		return
	}
	sessionKey, err := protector.DecryptKey(encryptedKey, sessionID)
	if err != nil {
		g.deleteTunnelKeys(sessionID)
		return
	}
	relayCipher, err := newTunnelRelayCipher(sessionID, sessionKey)
	if err != nil {
		g.deleteTunnelKeys(sessionID)
		return
	}

	loopCtx, loopCancel := context.WithCancel(parent)
	stopWithSession := context.AfterFunc(s.ctx, loopCancel)
	defer stopWithSession()

	workerRelay := &remoteTunnelWorker{
		clusterID: clusterID,
		sessionID: sessionID,
		cipher:    relayCipher,
		session:   s,
		cancel:    loopCancel,
	}
	st.mu.Lock()
	st.workerRelays[sessionID] = workerRelay
	st.mu.Unlock()

	defer func() {
		g.teardownWorkerRelay(sessionID)
		// Delete only the session key and C2W stream here; keep the W2C stream
		// so the client replica can read terminal KindClosed/KindError outputs
		// before deleting it (backed by tunnelStreamTTL).
		g.deleteWorkerTunnelKeys(sessionID)
	}()

	streamKey := tunnelC2WStreamKey(sessionID)
	lastID := "0-0"
	for {
		if loopCtx.Err() != nil {
			workerRelay.mu.Lock()
			skipClose := workerRelay.terminalOutputSent
			workerRelay.mu.Unlock()
			if !skipClose {
				_ = g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
					Payload: &platformv1.ControlEnvelope_TunnelCommand{
						TunnelCommand: &platformv1.WorkerTunnelCommand{SessionId: sessionID, Kind: tunnelKindClose},
					},
				})
			}
			return
		}
		res, err := g.config.Redis.XRead(loopCtx, &goredis.XReadArgs{
			Streams: []string{streamKey, lastID},
			Count:   16,
			Block:   tunnelStreamBlock,
		}).Result()
		if err != nil {
			if errors.Is(err, goredis.Nil) {
				if exists, existsErr := g.config.Redis.Exists(loopCtx, tunnelSessionKeyRedisKey(sessionID)).Result(); existsErr == nil && exists == 0 {
					_ = g.enqueueNonFatal(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: &platformv1.WorkerTunnelCommand{SessionId: sessionID, Kind: tunnelKindClose}}})
					return
				}
				continue
			}
			if loopCtx.Err() != nil {
				return
			}
			g.report(err)
			return
		}
		for _, stream := range res {
			for _, msg := range stream.Messages {
				lastID = msg.ID
				plain, decErr := workerRelay.cipher.decryptEntry(tunnelDirC2W, msg.Values)
				if decErr != nil {
					g.report(decErr)
					_ = g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
						Payload: &platformv1.ControlEnvelope_TunnelCommand{
							TunnelCommand: &platformv1.WorkerTunnelCommand{SessionId: sessionID, Kind: tunnelKindClose},
						},
					})
					return
				}
				var cmd platformv1.WorkerTunnelCommand
				if err := proto.Unmarshal(plain, &cmd); err != nil || cmd.SessionId != sessionID {
					_ = g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
						Payload: &platformv1.ControlEnvelope_TunnelCommand{
							TunnelCommand: &platformv1.WorkerTunnelCommand{SessionId: sessionID, Kind: tunnelKindClose},
						},
					})
					return
				}
				if err := g.enqueueNonFatal(s, &platformv1.ControlEnvelope{
					Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: &cmd},
				}); err != nil {
					return
				}
				if err := g.xdelTunnelEntry(loopCtx, streamKey, msg.ID); err != nil {
					g.report(err)
					return
				}
				if cmd.Kind == tunnelKindClose {
					g.deleteTunnelKeys(sessionID)
					return
				}
			}
		}
	}
}

func (g *Gateway) xaddEncrypted(ctx context.Context, streamKey string, c *tunnelRelayCipher, dir uint8, plain []byte) error {
	if !tunnelproto.ValidDirection(dir) {
		return ErrTunnelRelayIntegrity
	}
	// Serialize sequence allocation, encryption, and Redis XADD per direction
	// so stream entry order always matches monotonic seq order under concurrency.
	c.sendMu[dir].Lock()
	defer c.sendMu[dir].Unlock()
	seq, ctB64, err := c.encrypt(dir, plain)
	if err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, tunnelRedisOpTimeout)
	defer cancel()
	result, err := g.config.Redis.Eval(opCtx, `
if redis.call('EXISTS', KEYS[3]) == 0 then return -1 end
if redis.call('XLEN', KEYS[1]) >= tonumber(ARGV[1]) or tonumber(redis.call('GET', KEYS[2]) or '0') + string.len(ARGV[4]) > tonumber(ARGV[6]) then return 0 end
redis.call('XADD', KEYS[1], '*', 'dir', ARGV[2], 'seq', ARGV[3], 'ct', ARGV[4])
redis.call('INCRBY', KEYS[2], string.len(ARGV[4]))
redis.call('PEXPIRE', KEYS[1], ARGV[5])
redis.call('PEXPIRE', KEYS[2], ARGV[5])
redis.call('PEXPIRE', KEYS[3], ARGV[7])
return 1`, []string{streamKey, streamKey + ":bytes", tunnelSessionKeyRedisKey(strings.TrimPrefix(strings.TrimPrefix(streamKey, tunnelC2WPrefix), tunnelW2CPrefix))}, tunnelStreamMaxEntries, strconv.Itoa(int(dir)), strconv.FormatUint(seq, 10), ctB64, tunnelStreamTTL.Milliseconds(), tunnelStreamMaxBytes, tunnelSessionKeyTTL.Milliseconds()).Int()
	if err == nil && result == -1 {
		return workerprotocol.ErrIdentity
	}
	if err == nil && result == 0 {
		return workerprotocol.ErrSpoolFull
	}
	return err
}

func (g *Gateway) xdelTunnelEntry(ctx context.Context, key, id string) error {
	return g.config.Redis.Eval(ctx, `local e = redis.call('XRANGE', KEYS[1], ARGV[1], ARGV[1]); if #e == 0 then return 0 end; local fields = e[1][2]; local size = 0; for i = 1, #fields, 2 do if fields[i] == 'ct' then size = string.len(fields[i+1]) end end; if redis.call('XDEL', KEYS[1], ARGV[1]) == 1 then local n = redis.call('GET', KEYS[2]); if n then redis.call('SET', KEYS[2], math.max(0, tonumber(n)-size), 'KEEPTTL') end; return 1 end; return 0`, []string{key, key + ":bytes"}, id).Err()
}

func (g *Gateway) emitTunnelError(sessionID, code, msg string) {
	st := getTunnelState(g)
	st.mu.Lock()
	onOutput := st.onOutput
	st.mu.Unlock()
	if onOutput != nil {
		_ = onOutput(&platformv1.WorkerTunnelOutput{
			SessionId: sessionID,
			Kind:      tunnelKindError,
			ErrorCode: code,
			Message:   msg,
		})
	}
}

func (g *Gateway) teardownClientRelay(sessionID string, deleteKeys bool) {
	st := getTunnelState(g)
	st.mu.Lock()
	r := st.clientRelays[sessionID]
	if r != nil {
		delete(st.clientRelays, sessionID)
	}
	st.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		r.closed = true
		if r.cancel != nil {
			r.cancel()
		}
		r.mu.Unlock()
	}
	if deleteKeys {
		g.deleteTunnelKeys(sessionID)
	}
}

func (g *Gateway) teardownWorkerRelay(sessionID string) {
	st := getTunnelState(g)
	st.mu.Lock()
	r := st.workerRelays[sessionID]
	if r != nil {
		delete(st.workerRelays, sessionID)
	}
	st.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		r.closed = true
		if r.cancel != nil {
			r.cancel()
		}
		r.mu.Unlock()
	}
}

func (g *Gateway) deleteTunnelKeys(sessionID string) {
	if g.config.Redis == nil || sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), tunnelRedisOpTimeout)
	defer cancel()
	_ = g.config.Redis.Del(ctx,
		tunnelSessionKeyRedisKey(sessionID),
		tunnelC2WStreamKey(sessionID), tunnelC2WStreamKey(sessionID)+":bytes",
		tunnelW2CStreamKey(sessionID), tunnelW2CStreamKey(sessionID)+":bytes",
	).Err()
}

func (g *Gateway) deleteWorkerTunnelKeys(sessionID string) {
	if g.config.Redis == nil || sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), tunnelRedisOpTimeout)
	defer cancel()
	_ = g.config.Redis.Del(ctx,
		tunnelSessionKeyRedisKey(sessionID),
		tunnelC2WStreamKey(sessionID), tunnelC2WStreamKey(sessionID)+":bytes",
	).Err()
}

// tunnelRelayCipher seals and authenticates every Redis Stream entry with
// AES-256-GCM binding (sessionID, direction, seq) in the AAD and using a
// deterministic nonce derived from (direction, seq).
type tunnelRelayCipher struct {
	mu        sync.Mutex
	sendMu    [3]sync.Mutex
	sessionID string
	aead      cipher.AEAD
	sendSeq   [3]uint64
	recvSeq   [3]uint64
}

func newTunnelRelayCipher(sessionID string, key []byte) (*tunnelRelayCipher, error) {
	if sessionID == "" || len(key) != tunnelproto.KeySize {
		return nil, ErrTunnelRelayIntegrity
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &tunnelRelayCipher{
		sessionID: sessionID,
		aead:      aead,
		sendSeq:   [3]uint64{0, 1, 1},
		recvSeq:   [3]uint64{0, 1, 1},
	}, nil
}

func (c *tunnelRelayCipher) encrypt(dir uint8, plain []byte) (uint64, string, error) {
	if !tunnelproto.ValidDirection(dir) {
		return 0, "", ErrTunnelRelayIntegrity
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	seq := c.sendSeq[dir]
	if seq == 0 {
		return 0, "", ErrTunnelRelayIntegrity
	}
	c.sendSeq[dir] = seq + 1
	nonce := relayNonce(dir, seq)
	aad := relayAAD(c.sessionID, dir, seq)
	ct := c.aead.Seal(nil, nonce, plain, aad)
	return seq, base64.StdEncoding.EncodeToString(ct), nil
}

func (c *tunnelRelayCipher) decryptEntry(expectedDir uint8, values map[string]any) ([]byte, error) {
	dirStr, ok := values["dir"].(string)
	if !ok {
		return nil, ErrTunnelRelayIntegrity
	}
	dirVal, err := strconv.Atoi(dirStr)
	if err != nil || uint8(dirVal) != expectedDir {
		return nil, ErrTunnelRelayIntegrity
	}
	seqStr, ok := values["seq"].(string)
	if !ok {
		return nil, ErrTunnelRelayIntegrity
	}
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil || seq == 0 {
		return nil, ErrTunnelRelayIntegrity
	}
	ctB64, ok := values["ct"].(string)
	if !ok || ctB64 == "" {
		return nil, ErrTunnelRelayIntegrity
	}
	ct, err := base64.StdEncoding.DecodeString(ctB64)
	if err != nil {
		return nil, ErrTunnelRelayIntegrity
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	expectedSeq := c.recvSeq[expectedDir]
	if seq != expectedSeq {
		return nil, fmt.Errorf("%w: expected seq %d, got %d", ErrTunnelRelayIntegrity, expectedSeq, seq)
	}
	nonce := relayNonce(expectedDir, seq)
	aad := relayAAD(c.sessionID, expectedDir, seq)
	plain, err := c.aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: AEAD authentication failed", ErrTunnelRelayIntegrity)
	}
	c.recvSeq[expectedDir] = expectedSeq + 1
	return plain, nil
}

func relayNonce(dir uint8, seq uint64) []byte {
	nonce := make([]byte, 12)
	nonce[0] = dir
	binary.BigEndian.PutUint64(nonce[4:], seq)
	return nonce
}

func relayAAD(sessionID string, dir uint8, seq uint64) []byte {
	aad := make([]byte, 0, 4+len(sessionID)+1+8)
	aad = binary.BigEndian.AppendUint32(aad, uint32(len(sessionID)))
	aad = append(aad, sessionID...)
	aad = append(aad, dir)
	aad = binary.BigEndian.AppendUint64(aad, seq)
	return aad
}
