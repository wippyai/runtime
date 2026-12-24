// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/relay"
	"go.uber.org/zap"
)

type captureTopicReplies struct {
	readReplies  chan []byte
	writeReplies chan []byte
}

func (c *captureTopicReplies) Send(pkg *relay.Package) error {
	defer relay.ReleasePackage(pkg)
	for _, msg := range pkg.Messages {
		if len(msg.Payloads) == 0 {
			continue
		}
		raw, ok := msg.Payloads[0].Data().([]byte)
		if !ok {
			continue
		}
		cp := append([]byte(nil), raw...)
		switch msg.Topic {
		case topicKVReadResp:
			select {
			case c.readReplies <- cp:
			default:
			}
		case topicKVForwardResp:
			select {
			case c.writeReplies <- cp:
			default:
			}
		}
	}
	return nil
}

func makeReadReqPkg(from, to string, corr uint64, hop byte, key string) *relay.Package {
	env := make([]byte, 9+len(key))
	binary.BigEndian.PutUint64(env[:8], corr)
	env[8] = hop
	copy(env[9:], key)
	return relay.NewServicePackage(from, KVRaftHostID, to, KVRaftHostID, topicKVReadReq, payload.New(env))
}

func makeForwardReqPkg(from, to string, corr uint64, hop byte, data []byte) *relay.Package {
	env := make([]byte, 9+len(data))
	binary.BigEndian.PutUint64(env[:8], corr)
	env[8] = hop
	copy(env[9:], data)
	return relay.NewServicePackage(from, KVRaftHostID, to, KVRaftHostID, topicKVForwardReq, payload.New(env))
}

// TestRaftEngine_PreStartInboundReadReqRejectsWithoutPanic reproduces the
// startup race where KVRaftHostID is registered on the relay during Init and a
// peer sends topicKVReadReq to a rejoining node before kvEngine.Start(ctx) runs.
// Previously handleReadReq spawned forwardReadHop -> resolveForwardLeader which
// dereferenced a nil e.ctx and crashed the node with SIGSEGV.
func TestRaftEngine_PreStartInboundReadReqRejectsWithoutPanic(t *testing.T) {
	fsm := NewRaftFSM()
	r := newObservableFakeRaft("")
	capture := &captureTopicReplies{
		readReplies:  make(chan []byte, 4),
		writeReplies: make(chan []byte, 4),
	}
	eng := NewRaftEngine(r, fsm, "node-1", capture, zap.NewNop())

	require.NoError(t, eng.Send(makeReadReqPkg("node-2", "node-1", 42, 0, "_sys:registry:active:test")))

	select {
	case out := <-capture.readReplies:
		require.GreaterOrEqual(t, len(out), 29)
		require.Equal(t, uint64(42), binary.BigEndian.Uint64(out[:8]))
		require.NotZero(t, out[8]&2, "pre-start read request must reply with retryable not-leader flag")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for pre-start read rejection")
	}
}

func TestRaftEngine_PreStartInboundForwardReqRejectsAsNotLeader(t *testing.T) {
	fsm := NewRaftFSM()
	r := newObservableFakeRaft("")
	capture := &captureTopicReplies{
		readReplies:  make(chan []byte, 4),
		writeReplies: make(chan []byte, 4),
	}
	eng := NewRaftEngine(r, fsm, "node-1", capture, zap.NewNop())

	require.NoError(t, eng.Send(makeForwardReqPkg("node-2", "node-1", 99, 0, []byte("cmd"))))

	select {
	case out := <-capture.writeReplies:
		res := decodeForwardWriteResponse(out)
		require.ErrorIs(t, res.Err, errForwardNotLeader)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for pre-start write rejection")
	}
}

func TestRaftEngine_PreStartLocalForwardCallsDoNotPanicOnNilCtx(t *testing.T) {
	fsm := NewRaftFSM()
	r := newObservableFakeRaft("")
	eng := NewRaftEngine(r, fsm, "node-1", noopReceiver{}, zap.NewNop())
	eng.forwardWait = 120 * time.Millisecond

	_, err := eng.GetViaLeader("k")
	require.ErrorIs(t, err, errNoForwardLeader)

	_, err = eng.Set("k", []byte("v"))
	require.ErrorIs(t, err, errNoForwardLeader)
}

func TestRaftEngine_ConcurrentStartStopAndInboundRPCsRaceClean(t *testing.T) {
	fsm := NewRaftFSM()
	r := newObservableFakeRaft("")
	capture := &captureTopicReplies{
		readReplies:  make(chan []byte, 64),
		writeReplies: make(chan []byte, 64),
	}
	eng := NewRaftEngine(r, fsm, "node-1", capture, zap.NewNop())
	eng.forwardWait = 80 * time.Millisecond

	var wg sync.WaitGroup
	stopSenders := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for seq := uint64(1); ; seq++ {
				select {
				case <-stopSenders:
					return
				default:
				}
				_ = eng.Send(makeReadReqPkg("node-2", "node-1", uint64(id)*1000+seq, 0, "k"))
				_ = eng.Send(makeForwardReqPkg("node-2", "node-1", uint64(id)*1000+seq, 0, []byte("cmd")))
				time.Sleep(time.Millisecond)
			}
		}(i)
	}

	time.Sleep(15 * time.Millisecond)
	require.NoError(t, eng.Start(context.Background()))
	time.Sleep(30 * time.Millisecond)
	close(stopSenders)
	wg.Wait()
	require.NoError(t, eng.Stop())

	// Drain replies buffered during the concurrent storm before checking post-stop rejection.
	for {
		select {
		case <-capture.readReplies:
		default:
			goto drained
		}
	}
drained:

	// Inbound read after Stop must also reply cleanly without spawning work.
	require.NoError(t, eng.Send(makeReadReqPkg("node-2", "node-1", 777, 0, "k")))
	deadline := time.After(time.Second)
	for {
		select {
		case out := <-capture.readReplies:
			if len(out) >= 29 && binary.BigEndian.Uint64(out[:8]) == 777 {
				require.NotZero(t, out[8]&2)
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for post-stop read rejection")
		}
	}
}
