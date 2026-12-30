// SPDX-License-Identifier: MPL-2.0

package global

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	clusterapi "github.com/wippyai/runtime/api/cluster"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/topology/namereg/global"
)

// failingLeaderRaft is a leader whose Apply fails with a fixed error.
type failingLeaderRaft struct {
	*directApplyRaft
	err error
}

func (r *failingLeaderRaft) Apply([]byte, time.Duration) (*raftapi.ApplyResponse, error) {
	return nil, r.err
}

// newForwardPair wires a requester that forwards every command to a peer
// backed by peerRaft.
func newForwardPair(peerRaft raftapi.Service, peerFSM *FSM) *Service {
	xport := &crossClusterRouter{}
	ids := []string{"peer", "requester"}

	peer := NewService(peerRaft, peerFSM, &nopBus{}, nil, xport,
		&fakeMembership{local: "peer", ids: ids}, "peer", noopLogger(), nil, nil, nil)
	requester := NewService(newNoLeaderRaft(), NewFSM(), &nopBus{}, nil, xport,
		&fakeMembership{local: "requester", ids: ids}, "requester", noopLogger(), nil, nil, nil)
	requester.SetMemberDeriver((&fixedDeriver{members: []clusterapi.NodeID{"peer"}}).Derive)

	xport.wire("peer", peer)
	xport.wire("requester", requester)
	return requester
}

func registerCommand() *Command {
	return &Command{
		Type:   CmdRegister,
		Name:   "svc",
		PID:    makePID("requester", "host", "p1"),
		NodeID: "requester",
	}
}

func requireSameError(t *testing.T, want, got error) {
	t.Helper()
	require.Error(t, got)
	assert.Equal(t, want.Error(), got.Error())

	var wantErr, gotErr apierror.Error
	require.ErrorAs(t, want, &wantErr)
	require.ErrorAs(t, got, &gotErr)
	assert.Equal(t, wantErr.Kind(), gotErr.Kind())
	assert.Equal(t, wantErr.Retryable(), gotErr.Retryable())
}

func TestForwardedError_LeaderApply(t *testing.T) {
	cases := map[string]error{
		"retryable":             raftapi.ErrLeadershipLost,
		"not retryable":         global.ErrNameAlreadyRegistered,
		"retryable unspecified": apierror.New(apierror.Invalid, "bad command"),
		"wrapped":               fmt.Errorf("apply: %w", raftapi.ErrTimeout),
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			fsm := NewFSM()
			requester := newForwardPair(&failingLeaderRaft{newDirectApplyRaft(fsm, true), want}, fsm)

			_, err := requester.applyCommand(registerCommand())
			requireSameError(t, want, err)
		})
	}
}

func TestForwardedError_LeaderApplyWithoutKind(t *testing.T) {
	fsm := NewFSM()
	requester := newForwardPair(&failingLeaderRaft{newDirectApplyRaft(fsm, true), errors.New("disk full")}, fsm)

	_, err := requester.applyCommand(registerCommand())
	require.EqualError(t, err, "disk full")
	var typed apierror.Error
	assert.NotErrorAs(t, err, &typed)
}

func TestForwardedError_NonLeaderReportsNotLeader(t *testing.T) {
	requester := newForwardPair(newNoLeaderRaft(), NewFSM())

	_, err := requester.applyCommand(registerCommand())
	requireSameError(t, raftapi.ErrNotLeader, err)
	assert.ErrorIs(t, err, raftapi.ErrNotLeader)
}

func TestForwardedError_RegisterResult(t *testing.T) {
	fsm := NewFSM()
	leaderRaft := newDirectApplyRaft(fsm, true)
	requester := newForwardPair(leaderRaft, fsm)

	owner := makePID("peer", "host", "owner")
	data, err := EncodeCommand(&Command{Type: CmdRegister, Name: "svc", PID: owner, NodeID: "peer"})
	require.NoError(t, err)
	_, err = leaderRaft.Apply(data, time.Second)
	require.NoError(t, err)

	out, err := requester.RegisterScope(context.Background(), "svc",
		makePID("requester", "host", "p1"), global.Strong)
	requireSameError(t, global.ErrNameAlreadyRegistered, err)
	assert.ErrorIs(t, err, global.ErrNameAlreadyRegistered)
	assert.Equal(t, owner, out.ExistingPID)
}

// textOnlyBody and textOnlyRegisterResult are the wire shapes of a node that
// carries errors as text only.
type textOnlyBody struct {
	Err     string      `codec:"e,omitempty"`
	Result  []byte      `codec:"r,omitempty"`
	CmdKind CommandType `codec:"k"`
}

type textOnlyRegisterResult struct {
	Err         string  `codec:"e,omitempty"`
	PID         pid.PID `codec:"p,omitempty"`
	ExistingPID pid.PID `codec:"x,omitempty"`
	ResolvedPID pid.PID `codec:"r,omitempty"`
	FenceToken  uint64  `codec:"f,omitempty"`
	State       uint8   `codec:"s,omitempty"`
}

// textOnlyLeaderRouter answers every forwarded request with a fixed body.
type textOnlyLeaderRouter struct {
	requester *Service
	body      []byte
}

func (r *textOnlyLeaderRouter) Send(pkg *relay.Package) error {
	request := pkg.Messages[0].Payloads[0].Data().([]byte)
	envelope := binary.BigEndian.AppendUint64(nil, binary.BigEndian.Uint64(request[:8]))
	envelope = append(envelope, forwardWireMagic, forwardWireVersion)
	envelope = append(envelope, r.body...)
	relay.ReleasePackage(pkg)

	reply := relay.NewServicePackage("peer", HostID, "requester", HostID,
		topicForwardResponse, payload.New(envelope))
	return r.requester.Send(reply)
}

func TestForwardedError_ReadsTextOnlyEnvelope(t *testing.T) {
	apply := func(t *testing.T, body textOnlyBody) (any, error) {
		t.Helper()
		encoded, err := marshalMsgpack(body)
		require.NoError(t, err)
		router := &textOnlyLeaderRouter{body: encoded}
		requester := NewService(newNoLeaderRaft(), NewFSM(), &nopBus{}, nil, router,
			&fakeMembership{local: "requester", ids: []string{"peer", "requester"}},
			"requester", noopLogger(), nil, nil, nil)
		requester.SetMemberDeriver((&fixedDeriver{members: []clusterapi.NodeID{"peer"}}).Derive)
		router.requester = requester
		return requester.applyCommand(registerCommand())
	}
	var typed apierror.Error

	_, err := apply(t, textOnlyBody{CmdKind: CmdRegister, Err: "not the raft leader"})
	require.EqualError(t, err, "not the raft leader")
	assert.NotErrorAs(t, err, &typed)

	owner := makePID("peer", "host", "owner")
	blob, err := marshalMsgpack(textOnlyRegisterResult{Err: "name taken", ExistingPID: owner})
	require.NoError(t, err)
	resp, err := apply(t, textOnlyBody{CmdKind: CmdRegister, Result: blob})
	require.NoError(t, err)
	result, ok := resp.(*RegisterResult)
	require.True(t, ok)
	require.EqualError(t, result.Err, "name taken")
	assert.NotErrorAs(t, result.Err, &typed)
	assert.Equal(t, owner, result.ExistingPID)
}

func TestForwardedError_ReadableByTextOnlyNode(t *testing.T) {
	owner := makePID("peer", "host", "owner")
	blob, err := encodeFSMResult(CmdRegisterPending, &RegisterResult{
		Err:         global.ErrPendingConflict,
		ExistingPID: owner,
	})
	require.NoError(t, err)
	var result textOnlyRegisterResult
	require.NoError(t, unmarshalMsgpack(blob, &result))
	assert.Equal(t, global.ErrPendingConflict.Error(), result.Err)
	assert.Equal(t, owner, result.ExistingPID)

	envelope, err := encodeForwardResponse(7, CmdRegister, raftapi.ErrNotLeader, nil)
	require.NoError(t, err)
	var body textOnlyBody
	require.NoError(t, unmarshalMsgpack(envelope[10:], &body))
	assert.Equal(t, raftapi.ErrNotLeader.Error(), body.Err)
	assert.Equal(t, CmdRegister, body.CmdKind)
}
