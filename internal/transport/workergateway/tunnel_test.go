package workergateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

func newTestSecretBox(t *testing.T) *security.SecretBox {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}
	return box
}

func newTunnelTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("TEST_REDIS_ADDR unreachable: %v", err)
	}
	return client
}

func TestTunnelSingleReplicaInProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gw := &Gateway{
		sessions: map[string]*session{
			"cluster-local": {
				ctx:   ctx,
				queue: make(chan *platformv1.ControlEnvelope, 16),
			},
		},
	}

	gotOut := make(chan *platformv1.WorkerTunnelOutput, 1)
	gw.SetTunnelOutputHandler(func(out *platformv1.WorkerTunnelOutput) error {
		gotOut <- out
		return nil
	})

	if err := gw.OpenTunnel(ctx, "cluster-local", &platformv1.WorkerTunnelCommand{
		SessionId:  "tun-local-1",
		Kind:       tunnelKindOpen,
		TargetPort: 8080,
	}); err != nil {
		t.Fatalf("OpenTunnel: %v", err)
	}
	if err := gw.SendTunnelFrame(ctx, "cluster-local", "tun-local-1", []byte("abc")); err != nil {
		t.Fatalf("SendTunnelFrame: %v", err)
	}
	if err := gw.CloseTunnel(ctx, "cluster-local", "tun-local-1"); err != nil {
		t.Fatalf("CloseTunnel: %v", err)
	}

	s := gw.sessions["cluster-local"]
	if len(s.queue) != 3 {
		t.Fatalf("expected 3 queued envelopes, got %d", len(s.queue))
	}
	if (<-s.queue).GetTunnelCommand().GetKind() != tunnelKindOpen {
		t.Fatal("expected OPEN")
	}
	if !bytes.Equal((<-s.queue).GetTunnelCommand().GetFrame(), []byte("abc")) {
		t.Fatal("expected FRAME payload")
	}
	if (<-s.queue).GetTunnelCommand().GetKind() != tunnelKindClose {
		t.Fatal("expected CLOSE")
	}

	if err := gw.HandleTunnelOutput(&platformv1.WorkerTunnelOutput{SessionId: "tun-local-1", Kind: tunnelKindOpened}); err != nil {
		t.Fatalf("HandleTunnelOutput: %v", err)
	}
	if (<-gotOut).Kind != tunnelKindOpened {
		t.Fatal("expected OPENED output")
	}
}

func TestTunnelRedisRelayFailsClosedWithoutProtector(t *testing.T) {
	redisClient := newTunnelTestRedis(t)
	gw := &Gateway{
		config:   Config{Redis: redisClient, ServerID: "gw-noprot"},
		sessions: map[string]*session{},
	}
	err := gw.OpenTunnel(context.Background(), "cluster-remote", &platformv1.WorkerTunnelCommand{
		SessionId:  "tun-noprot",
		Kind:       tunnelKindOpen,
		TargetPort: 8080,
	})
	if !errors.Is(err, ErrTunnelKeyProtectorRequired) {
		t.Fatalf("got err %v, want ErrTunnelKeyProtectorRequired", err)
	}
}

func TestTunnelRedisRelayEncryptedOrderedAndTamperProof(t *testing.T) {
	redisClient := newTunnelTestRedis(t)
	box := newTestSecretBox(t)
	protector := SecretBoxKeyProtector(box)

	tag := fmt.Sprintf("%d", time.Now().UnixNano())
	clusterID := "cluster-tun-" + tag
	sessionID := "tun-redis-" + tag
	plaintextSecret := []byte("TOP-SECRET-TUNNEL-PLAINTEXT-" + tag)

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()

	workerQueue := make(chan *platformv1.ControlEnvelope, 32)
	gwWorker := &Gateway{
		config: Config{Redis: redisClient, ServerID: "gw-worker-" + tag},
		sessions: map[string]*session{
			clusterID: {ctx: workerCtx, queue: workerQueue},
		},
	}
	gwWorker.SetTunnelKeyProtector(protector)

	gwClient := &Gateway{
		config:   Config{Redis: redisClient, ServerID: "gw-client-" + tag},
		sessions: map[string]*session{},
	}
	gwClient.SetTunnelKeyProtector(protector)

	clientOutputs := make(chan *platformv1.WorkerTunnelOutput, 32)
	gwClient.SetTunnelOutputHandler(func(out *platformv1.WorkerTunnelOutput) error {
		clientOutputs <- out
		return nil
	})

	if err := gwWorker.StartTunnelRelayConsumer(workerCtx, clusterID); err != nil {
		t.Fatalf("StartTunnelRelayConsumer: %v", err)
	}
	t.Cleanup(func() {
		gwClient.teardownClientRelay(sessionID, true)
		gwWorker.teardownWorkerRelay(sessionID)
	})

	if err := gwClient.OpenTunnel(context.Background(), clusterID, &platformv1.WorkerTunnelCommand{
		SessionId:   sessionID,
		Kind:        tunnelKindOpen,
		WorkspaceId: "ws-1",
		TargetPort:  5432,
	}); err != nil {
		t.Fatalf("OpenTunnel: %v", err)
	}

	// Send ordered frames containing recognizable plaintext.
	for i := 1; i <= 3; i++ {
		payload := append([]byte(nil), plaintextSecret...)
		payload = append(payload, byte('0'+i))
		if err := gwClient.SendTunnelFrame(context.Background(), clusterID, sessionID, payload); err != nil {
			t.Fatalf("SendTunnelFrame(%d): %v", i, err)
		}
	}

	// Verify raw Redis stream entries NEVER contain plaintext bytes.
	entries, err := redisClient.XRange(context.Background(), tunnelC2WStreamKey(sessionID), "-", "+").Result()
	if err != nil {
		t.Fatalf("read encrypted entries: %v", err)
	}
	for _, entry := range entries {
		raw := fmt.Sprintf("%v", entry.Values)
		if strings.Contains(raw, string(plaintextSecret)) {
			t.Fatalf("Redis stream leaked plaintext bytes: %s", raw)
		}
	}

	// Worker replica must receive OPEN + 3 frames strictly in order.
	expectCmd := func(wantKind string, wantPayload []byte) {
		t.Helper()
		select {
		case env := <-workerQueue:
			cmd := env.GetTunnelCommand()
			if cmd == nil || cmd.Kind != wantKind {
				t.Fatalf("got cmd %+v, want kind %s", cmd, wantKind)
			}
			if wantPayload != nil && !bytes.Equal(cmd.Frame, wantPayload) {
				t.Fatalf("payload mismatch: got %q want %q", cmd.Frame, wantPayload)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", wantKind)
		}
	}
	expectCmd(tunnelKindOpen, nil)
	for i := 1; i <= 3; i++ {
		want := append(append([]byte(nil), plaintextSecret...), byte('0'+i))
		expectCmd(tunnelKindFrame, want)
	}

	// Worker sends OPENED + 2 ordered output frames back to client replica.
	if err := gwWorker.HandleTunnelOutput(&platformv1.WorkerTunnelOutput{SessionId: sessionID, Kind: tunnelKindOpened}); err != nil {
		t.Fatalf("HandleTunnelOutput OPENED: %v", err)
	}
	for i := 1; i <= 2; i++ {
		payload := append(append([]byte(nil), plaintextSecret...), byte('A'+i-1))
		if err := gwWorker.HandleTunnelOutput(&platformv1.WorkerTunnelOutput{SessionId: sessionID, Kind: tunnelKindFrame, Frame: payload}); err != nil {
			t.Fatalf("HandleTunnelOutput FRAME %d: %v", i, err)
		}
	}

	expectOut := func(wantKind string, wantPayload []byte) {
		t.Helper()
		select {
		case out := <-clientOutputs:
			if out.Kind != wantKind {
				t.Fatalf("got output kind %s, want %s (err=%s)", out.Kind, wantKind, out.ErrorCode)
			}
			if wantPayload != nil && !bytes.Equal(out.Frame, wantPayload) {
				t.Fatalf("output payload mismatch: got %q want %q", out.Frame, wantPayload)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for output %s", wantKind)
		}
	}
	expectOut(tunnelKindOpened, nil)
	expectOut(tunnelKindFrame, append(append([]byte(nil), plaintextSecret...), 'A'))
	expectOut(tunnelKindFrame, append(append([]byte(nil), plaintextSecret...), 'B'))

	// Inject tampered ciphertext into W2C stream; client replica must fail closed!
	if err := redisClient.XAdd(context.Background(), &goredis.XAddArgs{
		Stream: tunnelW2CStreamKey(sessionID),
		Values: map[string]any{
			"dir": fmt.Sprintf("%d", tunnelDirW2C),
			"seq": "4",
			"ct":  "AAAAdGFtcGVyZWQ=",
		},
	}).Err(); err != nil {
		t.Fatalf("inject tampered entry: %v", err)
	}

	select {
	case out := <-clientOutputs:
		if out.Kind != tunnelKindError || out.ErrorCode != "INTEGRITY_ERROR" {
			t.Fatalf("expected INTEGRITY_ERROR on tampered ciphertext, got %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tamper failure")
	}
}

func TestTunnelRelayCipherRejectsOutOfOrder(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	sender, err := newTunnelRelayCipher("tun-seq", key)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := newTunnelRelayCipher("tun-seq", key)
	if err != nil {
		t.Fatal(err)
	}
	_, ct1, _ := sender.encrypt(tunnelDirC2W, []byte("one"))
	seq2, ct2, _ := sender.encrypt(tunnelDirC2W, []byte("two"))

	// Presenting seq 2 before seq 1 must fail closed.
	if _, err := receiver.decryptEntry(tunnelDirC2W, map[string]any{
		"dir": fmt.Sprintf("%d", tunnelDirC2W),
		"seq": fmt.Sprintf("%d", seq2),
		"ct":  ct2,
	}); !errors.Is(err, ErrTunnelRelayIntegrity) {
		t.Fatalf("expected ErrTunnelRelayIntegrity for out-of-order seq, got %v", err)
	}

	// seq 1 still succeeds because recvSeq was not advanced on rejection.
	plain, err := receiver.decryptEntry(tunnelDirC2W, map[string]any{
		"dir": fmt.Sprintf("%d", tunnelDirC2W),
		"seq": "1",
		"ct":  ct1,
	})
	if err != nil || string(plain) != "one" {
		t.Fatalf("expected seq 1 decrypt to succeed, got %q err=%v", plain, err)
	}
}

func TestTunnelRedisRelayConcurrentSendOrdering(t *testing.T) {
	redisClient := newTunnelTestRedis(t)
	box := newTestSecretBox(t)
	protector := SecretBoxKeyProtector(box)

	tag := fmt.Sprintf("%d", time.Now().UnixNano())
	clusterID := "cluster-conc-" + tag
	sessionID := "tun-conc-" + tag

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()

	workerQueue := make(chan *platformv1.ControlEnvelope, 64)
	gwWorker := &Gateway{
		config: Config{Redis: redisClient, ServerID: "gw-w-" + tag},
		sessions: map[string]*session{
			clusterID: {ctx: workerCtx, queue: workerQueue},
		},
	}
	gwWorker.SetTunnelKeyProtector(protector)

	gwClient := &Gateway{
		config:   Config{Redis: redisClient, ServerID: "gw-c-" + tag},
		sessions: map[string]*session{},
	}
	gwClient.SetTunnelKeyProtector(protector)

	if err := gwWorker.StartTunnelRelayConsumer(workerCtx, clusterID); err != nil {
		t.Fatalf("StartTunnelRelayConsumer: %v", err)
	}
	t.Cleanup(func() {
		gwClient.teardownClientRelay(sessionID, true)
		gwWorker.teardownWorkerRelay(sessionID)
	})

	if err := gwClient.OpenTunnel(context.Background(), clusterID, &platformv1.WorkerTunnelCommand{
		SessionId:   sessionID,
		Kind:        tunnelKindOpen,
		WorkspaceId: "ws-1",
		TargetPort:  8080,
	}); err != nil {
		t.Fatalf("OpenTunnel: %v", err)
	}

	const total = 32
	var wg sync.WaitGroup
	errCh := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("frame-%02d", idx))
			if err := gwClient.SendTunnelFrame(context.Background(), clusterID, sessionID, payload); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SendTunnelFrame failed: %v", err)
	}

	// Worker must receive OPEN followed by all 32 frames with zero integrity errors.
	select {
	case env := <-workerQueue:
		if env.GetTunnelCommand().GetKind() != tunnelKindOpen {
			t.Fatalf("expected OPEN first, got %+v", env.GetTunnelCommand())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OPEN")
	}

	seen := make(map[string]bool, total)
	for i := 0; i < total; i++ {
		select {
		case env := <-workerQueue:
			cmd := env.GetTunnelCommand()
			if cmd == nil || cmd.Kind != tunnelKindFrame {
				t.Fatalf("frame %d: unexpected cmd %+v", i, cmd)
			}
			seen[string(cmd.Frame)] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for frame %d/%d", i+1, total)
		}
	}
	if len(seen) != total {
		t.Fatalf("expected %d distinct frames, got %d", total, len(seen))
	}
}

func TestTunnelRedisRelayPreservesTerminalErrorOnWorkerTeardown(t *testing.T) {
	redisClient := newTunnelTestRedis(t)
	box := newTestSecretBox(t)
	protector := SecretBoxKeyProtector(box)

	tag := fmt.Sprintf("%d", time.Now().UnixNano())
	clusterID := "cluster-term-" + tag
	sessionID := "tun-term-" + tag

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()

	workerQueue := make(chan *platformv1.ControlEnvelope, 16)
	gwWorker := &Gateway{
		config: Config{Redis: redisClient, ServerID: "gw-wt-" + tag},
		sessions: map[string]*session{
			clusterID: {ctx: workerCtx, queue: workerQueue},
		},
	}
	gwWorker.SetTunnelKeyProtector(protector)

	gwClient := &Gateway{
		config:   Config{Redis: redisClient, ServerID: "gw-ct-" + tag},
		sessions: map[string]*session{},
	}
	gwClient.SetTunnelKeyProtector(protector)

	clientOutputs := make(chan *platformv1.WorkerTunnelOutput, 8)
	gwClient.SetTunnelOutputHandler(func(out *platformv1.WorkerTunnelOutput) error {
		clientOutputs <- out
		return nil
	})

	if err := gwWorker.StartTunnelRelayConsumer(workerCtx, clusterID); err != nil {
		t.Fatalf("StartTunnelRelayConsumer: %v", err)
	}
	t.Cleanup(func() {
		gwClient.teardownClientRelay(sessionID, true)
		gwWorker.teardownWorkerRelay(sessionID)
	})

	if err := gwClient.OpenTunnel(context.Background(), clusterID, &platformv1.WorkerTunnelCommand{
		SessionId:   sessionID,
		Kind:        tunnelKindOpen,
		WorkspaceId: "ws-1",
		TargetPort:  8080,
	}); err != nil {
		t.Fatalf("OpenTunnel: %v", err)
	}

	// Wait for worker side to pick up OPEN so workerRelays[sessionID] is registered.
	select {
	case env := <-workerQueue:
		if env.GetTunnelCommand().GetKind() != tunnelKindOpen {
			t.Fatalf("expected OPEN, got %+v", env.GetTunnelCommand())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OPEN")
	}

	// Emit terminal FORBIDDEN error; worker tears down immediately.
	if err := gwWorker.HandleTunnelOutput(&platformv1.WorkerTunnelOutput{
		SessionId: sessionID,
		Kind:      tunnelKindError,
		ErrorCode: "FORBIDDEN",
		Message:   "denied",
	}); err != nil {
		t.Fatalf("HandleTunnelOutput: %v", err)
	}

	// Replica A must still reliably receive FORBIDDEN from w2c stream.
	select {
	case out := <-clientOutputs:
		if out.Kind != tunnelKindError || out.ErrorCode != "FORBIDDEN" {
			t.Fatalf("expected ERROR FORBIDDEN, got %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for terminal FORBIDDEN error on client replica")
	}

	// Verify no redundant KindClose was pushed back to the worker queue.
	select {
	case env := <-workerQueue:
		t.Fatalf("unexpected redundant command sent to worker after terminal output: %+v", env.GetTunnelCommand())
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTunnelConsumerReconnectAndGatewayWait(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	name := fmt.Sprintf("tunnel-life-%d", time.Now().UnixNano())
	redisClient := goredis.NewClient(&goredis.Options{Addr: addr, ClientName: name})
	defer redisClient.Close()
	gw := &Gateway{config: Config{Redis: redisClient, ServerID: name}, sessions: map[string]*session{}, closing: make(chan struct{})}
	gw.relay = newGatewayRelay(gw)
	gw.SetTunnelKeyProtector(SecretBoxKeyProtector(newTestSecretBox(t)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cluster := name + "-cluster"
	if err := gw.StartTunnelRelayConsumer(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	count := func() int64 {
		result, err := redisClient.PubSubNumSub(context.Background(), tunnelOpenChannel(cluster)).Result()
		if err != nil {
			return 0
		}
		return result[tunnelOpenChannel(cluster)]
	}
	if count() != 1 {
		t.Fatal("tunnel subscription absent")
	}
	clients, err := redisClient.ClientList(context.Background()).Result()
	if err != nil {
		t.Fatal(err)
	}
	killed := 0
	for _, line := range strings.Split(clients, "\n") {
		if !strings.Contains(line, "name="+name+" ") || !strings.Contains(line, "sub=1 ") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if strings.HasPrefix(field, "id=") {
				id := strings.TrimPrefix(field, "id=")
				if err := redisClient.Do(context.Background(), "CLIENT", "KILL", "ID", id).Err(); err != nil {
					t.Fatal(err)
				}
				killed++
			}
		}
	}
	if killed == 0 {
		t.Fatal("could not find dedicated pubsub connection")
	}
	waitUntil(t, func() bool { return count() == 1 })
	gw.Close()
	done := make(chan struct{})
	go func() { gw.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway Wait did not drain tunnel consumer")
	}
	st := getTunnelState(gw)
	st.mu.Lock()
	remaining := len(st.consumerStops)
	st.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("consumer remains after Wait: %d", remaining)
	}
}

func TestTunnelConsumerCancelAfterFailedReconnect(t *testing.T) {
	client := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1"})
	defer client.Close()
	pubsub := client.Subscribe(context.Background(), "test")
	messages := make(chan *goredis.Message)
	close(messages)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	retried := make(chan struct{})
	done := make(chan struct{})
	g := &Gateway{}
	go func() {
		defer close(done)
		g.runTunnelRelayConsumer(ctx, "cluster", pubsub, messages, func() (*goredis.PubSub, <-chan *goredis.Message, error) {
			close(retried)
			return nil, nil, errors.New("reconnect failed")
		})
	}()
	select {
	case <-retried:
	case <-time.After(5 * time.Second):
		t.Fatal("reconnect was not attempted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not stop after cancellation")
	}
}

func TestTunnelStreamCapAndDeliveredCleanup(t *testing.T) {
	redisClient := newTunnelTestRedis(t)
	id := fmt.Sprintf("bounded-%d", time.Now().UnixNano())
	gw := &Gateway{config: Config{Redis: redisClient}}
	defer gw.deleteTunnelKeys(id)
	key := tunnelW2CStreamKey(id)
	if err := redisClient.Set(context.Background(), tunnelSessionKeyRedisKey(id), "key", tunnelSessionKeyTTL).Err(); err != nil {
		t.Fatal(err)
	}
	cipher, err := newTunnelRelayCipher(id, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < tunnelStreamMaxEntries; i++ {
		if err := gw.xaddEncrypted(context.Background(), key, cipher, tunnelDirW2C, []byte("frame")); err != nil {
			t.Fatal(err)
		}
	}
	if err := gw.xaddEncrypted(context.Background(), key, cipher, tunnelDirW2C, []byte("overflow")); !errors.Is(err, workerprotocol.ErrSpoolFull) {
		t.Fatalf("expected cap, got %v", err)
	}
	if n := redisClient.XLen(context.Background(), key).Val(); n != tunnelStreamMaxEntries {
		t.Fatalf("length = %d", n)
	}
	gw.deleteTunnelKeys(id)
	if n := redisClient.Exists(context.Background(), key).Val(); n != 0 {
		t.Fatal("stream still exists")
	}
}

func TestTunnelRelayConcurrentSendAndClose(t *testing.T) {
	client := newTunnelTestRedis(t)
	id := fmt.Sprintf("race-%d", time.Now().UnixNano())
	gw := &Gateway{config: Config{Redis: client}}
	cipher, err := newTunnelRelayCipher(id, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	relay := &remoteTunnelClient{sessionID: id, cipher: cipher, cancel: cancel}
	st := getTunnelState(gw)
	st.mu.Lock()
	st.clientRelays[id] = relay
	st.mu.Unlock()
	if err := client.Set(ctx, tunnelSessionKeyRedisKey(id), "key", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); gw.consumeRemoteTunnelOutput(ctx, relay) }()
	if err := client.XAdd(ctx, &goredis.XAddArgs{Stream: tunnelW2CStreamKey(id), Values: map[string]any{"dir": "2", "seq": "1", "ct": "bad"}}).Err(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = gw.sendRemoteTunnelCommand(ctx, id, &platformv1.WorkerTunnelCommand{SessionId: id, Kind: tunnelKindFrame})
			}
		}()
	}
	wg.Add(1)
	go func() { defer wg.Done(); gw.teardownClientRelay(id, true) }()
	wg.Wait()
	select {
	case <-loopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("relay reader did not exit")
	}
}

func TestTunnelRedisStreamsDrainAcrossWindows(t *testing.T) {
	r := newTunnelTestRedis(t)
	id := fmt.Sprintf("windows-%d", time.Now().UnixNano())
	cluster := "cluster-" + id
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queue := make(chan *platformv1.ControlEnvelope, 128)
	worker := &Gateway{config: Config{Redis: r}, sessions: map[string]*session{cluster: {ctx: ctx, queue: queue}}}
	client := &Gateway{config: Config{Redis: r}, sessions: map[string]*session{}}
	protector := SecretBoxKeyProtector(newTestSecretBox(t))
	worker.SetTunnelKeyProtector(protector)
	client.SetTunnelKeyProtector(protector)
	outputs := make(chan *platformv1.WorkerTunnelOutput, 128)
	client.SetTunnelOutputHandler(func(out *platformv1.WorkerTunnelOutput) error { outputs <- out; return nil })
	if err := worker.StartTunnelRelayConsumer(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	defer client.teardownClientRelay(id, true)
	if err := client.OpenTunnel(ctx, cluster, &platformv1.WorkerTunnelCommand{SessionId: id, Kind: tunnelKindOpen}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-queue:
	case <-time.After(5 * time.Second):
		t.Fatal("open timeout")
	}
	for i := 0; i < 1100; i++ {
		if err := client.SendTunnelFrame(ctx, cluster, id, []byte("frame")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-queue:
		case <-time.After(5 * time.Second):
			t.Fatal("command timeout")
		}
		if err := worker.HandleTunnelOutput(&platformv1.WorkerTunnelOutput{SessionId: id, Kind: tunnelKindFrame, Frame: []byte("reply")}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-outputs:
		case <-time.After(5 * time.Second):
			t.Fatal("output timeout")
		}
		for _, key := range []string{tunnelC2WStreamKey(id), tunnelW2CStreamKey(id)} {
			if n := r.XLen(ctx, key).Val(); n > 16 {
				t.Fatalf("stream grew to %d", n)
			}
		}
	}
	if err := worker.HandleTunnelOutput(&platformv1.WorkerTunnelOutput{SessionId: id, Kind: tunnelKindClosed}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-outputs:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal timeout")
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.Exists(ctx, tunnelC2WStreamKey(id), tunnelW2CStreamKey(id)).Val() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("stream keys remain")
		}
		time.Sleep(time.Millisecond * 10)
	}
}

func TestTunnelUnreadByteCapAndRecovery(t *testing.T) {
	r := newTunnelTestRedis(t)
	id := fmt.Sprintf("byte-cap-%d", time.Now().UnixNano())
	gw := &Gateway{config: Config{Redis: r}}
	defer gw.deleteTunnelKeys(id)
	key := tunnelC2WStreamKey(id)
	if err := r.Set(context.Background(), tunnelSessionKeyRedisKey(id), "key", tunnelSessionKeyTTL).Err(); err != nil {
		t.Fatal(err)
	}
	c, err := newTunnelRelayCipher(id, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for ; count < tunnelStreamMaxEntries; count++ {
		err = gw.xaddEncrypted(context.Background(), key, c, tunnelDirC2W, make([]byte, 64<<10))
		if errors.Is(err, workerprotocol.ErrSpoolFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if count == 0 || count >= tunnelStreamMaxEntries {
		t.Fatalf("byte cap did not reject early: %d", count)
	}
	entries, err := r.XRange(context.Background(), key, "-", "+").Result()
	if err != nil || len(entries) != count {
		t.Fatalf("unread entries trimmed: %d/%d %v", len(entries), count, err)
	}
	if err := gw.xdelTunnelEntry(context.Background(), key, entries[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := gw.xaddEncrypted(context.Background(), key, c, tunnelDirC2W, make([]byte, 64<<10)); err != nil {
		t.Fatalf("budget not recovered: %v", err)
	}
}

func TestTunnelClientCloseCleansRelaysWithoutWorkerOutput(t *testing.T) {
	r := newTunnelTestRedis(t)
	id := fmt.Sprintf("close-%d", time.Now().UnixNano())
	cluster := "cluster-" + id
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queue := make(chan *platformv1.ControlEnvelope, 8)
	worker := &Gateway{config: Config{Redis: r}, sessions: map[string]*session{cluster: {ctx: ctx, queue: queue}}}
	client := &Gateway{config: Config{Redis: r}, sessions: map[string]*session{}}
	protector := SecretBoxKeyProtector(newTestSecretBox(t))
	worker.SetTunnelKeyProtector(protector)
	client.SetTunnelKeyProtector(protector)
	if err := worker.StartTunnelRelayConsumer(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	defer client.deleteTunnelKeys(id)
	if err := client.OpenTunnel(ctx, cluster, &platformv1.WorkerTunnelCommand{SessionId: id, Kind: tunnelKindOpen}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-queue:
	case <-time.After(5 * time.Second):
		t.Fatal("open timeout")
	}
	if err := client.CloseTunnel(ctx, cluster, id); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-queue:
		if msg.GetTunnelCommand().Kind != tunnelKindClose {
			t.Fatal("expected CLOSE")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close timeout")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cs := getTunnelState(client)
		cs.mu.Lock()
		_, c := cs.clientRelays[id]
		cs.mu.Unlock()
		ws := getTunnelState(worker)
		ws.mu.Lock()
		_, w := ws.workerRelays[id]
		ws.mu.Unlock()
		if !c && !w && r.Exists(ctx, tunnelSessionKeyRedisKey(id), tunnelC2WStreamKey(id), tunnelC2WStreamKey(id)+":bytes", tunnelW2CStreamKey(id), tunnelW2CStreamKey(id)+":bytes").Val() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("relay or keys remain after CLOSE")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTunnelRedisActivityRenewsSessionAndCloseRemovesKeys(t *testing.T) {
	client := newTunnelTestRedis(t)
	oldSession, oldStream := tunnelSessionKeyTTL, tunnelStreamTTL
	tunnelSessionKeyTTL, tunnelStreamTTL = 300*time.Millisecond, 300*time.Millisecond
	defer func() { tunnelSessionKeyTTL, tunnelStreamTTL = oldSession, oldStream }()
	ctx := context.Background()
	gw := &Gateway{config: Config{Redis: client}}
	for _, mode := range []string{"bidirectional", "unidirectional", "idle"} {
		t.Run(mode, func(t *testing.T) {
			id := fmt.Sprintf("ttl-%s-%d", mode, time.Now().UnixNano())
			defer gw.deleteTunnelKeys(id)
			if err := client.Set(ctx, tunnelSessionKeyRedisKey(id), "key", tunnelSessionKeyTTL).Err(); err != nil {
				t.Fatal(err)
			}
			cipher, err := newTunnelRelayCipher(id, make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			if mode == "idle" {
				time.Sleep(700 * time.Millisecond)
				if client.Exists(ctx, tunnelSessionKeyRedisKey(id)).Val() != 0 {
					t.Fatal("idle session survived")
				}
				return
			}
			for i := 0; i < 8; i++ {
				if err := gw.xaddEncrypted(ctx, tunnelC2WStreamKey(id), cipher, tunnelDirC2W, []byte("frame")); err != nil {
					t.Fatal(err)
				}
				if mode == "bidirectional" {
					if err := gw.xaddEncrypted(ctx, tunnelW2CStreamKey(id), cipher, tunnelDirW2C, []byte("frame")); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			if client.Exists(ctx, tunnelSessionKeyRedisKey(id)).Val() != 1 {
				t.Fatal("live session expired")
			}
			gw.teardownClientRelay(id, true)
			keys := []string{tunnelSessionKeyRedisKey(id), tunnelC2WStreamKey(id), tunnelC2WStreamKey(id) + ":bytes", tunnelW2CStreamKey(id), tunnelW2CStreamKey(id) + ":bytes"}
			if n := client.Exists(ctx, keys...).Val(); n != 0 {
				t.Fatalf("%d keys remain", n)
			}
			if err := gw.xaddEncrypted(ctx, tunnelW2CStreamKey(id), cipher, tunnelDirW2C, []byte("late")); !errors.Is(err, workerprotocol.ErrIdentity) {
				t.Fatalf("late output: %v", err)
			}
			if n := client.Exists(ctx, keys...).Val(); n != 0 {
				t.Fatalf("late output recreated %d keys", n)
			}
		})
	}
}

func TestTunnelLateOutputDuringWorkerRelayTeardown(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	gw := env.gateway
	gw.mu.Lock()
	s := gw.sessions["301"]
	gw.mu.Unlock()
	if s == nil {
		t.Fatal("worker stream is not active")
	}
	ctx := context.Background()
	const first = "barrier-first"
	if err := gw.OpenTunnel(ctx, "301", &platformv1.WorkerTunnelCommand{SessionId: first, Kind: tunnelKindOpen}); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Receive(); err != nil || msg.GetTunnelCommand().GetSessionId() != first {
		t.Fatalf("first tunnel open: %v, %v", msg, err)
	}
	st := getTunnelState(gw)
	relay := &remoteTunnelWorker{sessionID: first, session: s}
	st.mu.Lock()
	st.workerRelays[first] = relay
	st.mu.Unlock()
	defer gw.teardownWorkerRelay(first)

	arrived, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	joined := false
	tunnelOutputTestHook = func() { close(arrived); <-release }
	go func() {
		done <- gw.receive(ctx, s, &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_TunnelOutput{TunnelOutput: &platformv1.WorkerTunnelOutput{SessionId: first, Kind: tunnelKindFrame}}})
	}()
	defer func() {
		closeRelease()
		if !joined {
			<-done
		}
		tunnelOutputTestHook = nil
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("output did not reach barrier")
	}
	gw.teardownWorkerRelay(first)
	relay.mu.Lock()
	closed := relay.closed
	relay.mu.Unlock()
	if !closed {
		t.Fatal("relay was not closed")
	}
	closeRelease()
	err := <-done
	joined = true
	if err != nil {
		t.Fatalf("late output: %v", err)
	}
	tunnelOutputTestHook = nil
	if err := gw.receive(ctx, s, &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: &platformv1.WorkerHeartbeat{}}}); err != nil {
		t.Fatalf("heartbeat after teardown: %v", err)
	}
	const second = "barrier-second"
	if err := gw.OpenTunnel(ctx, "301", &platformv1.WorkerTunnelCommand{SessionId: second, Kind: tunnelKindOpen}); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Receive(); err != nil || msg.GetTunnelCommand().GetSessionId() != second {
		t.Fatalf("second tunnel open: %v, %v", msg, err)
	}
	if err := gw.SendTunnelFrame(ctx, "301", second, []byte("frame")); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Receive(); err != nil || !bytes.Equal(msg.GetTunnelCommand().GetFrame(), []byte("frame")) {
		t.Fatalf("second tunnel frame: %v, %v", msg, err)
	}
}
