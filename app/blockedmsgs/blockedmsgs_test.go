package blockedmsgs

import (
	"context"
	"errors"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	grpc1 "github.com/cosmos/gogoproto/grpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	protov2 "google.golang.org/protobuf/proto"

	bstypes "github.com/babylonlabs-io/babylon/v4/x/btcstaking/types"
)

var grantee = sdk.AccAddress("grantee_____________")

type mockTx struct {
	msgs []sdk.Msg
}

func (t mockTx) GetMsgs() []sdk.Msg { return t.msgs }

func (t mockTx) GetMsgsV2() ([]protov2.Message, error) { return nil, nil }

type mockCircuit struct {
	allowed bool
	err     error
	calls   int
}

func (c *mockCircuit) IsAllowed(_ context.Context, _ string) (bool, error) {
	c.calls++
	return c.allowed, c.err
}

func TestIsBlocked(t *testing.T) {
	tests := []struct {
		msg      sdk.Msg
		expBlock bool
	}{
		{msg: &bstypes.MsgCreateBTCDelegation{}, expBlock: true},
		{msg: &bstypes.MsgBtcStakeExpand{}, expBlock: true},
		{msg: &bstypes.MsgCreateFinalityProvider{}, expBlock: true},
		{msg: &bstypes.MsgBTCUndelegate{}, expBlock: false},
		{msg: &bstypes.MsgAddCovenantSigs{}, expBlock: false},
		{msg: &bstypes.MsgAddBTCDelegationInclusionProof{}, expBlock: false},
		{msg: &bstypes.MsgEditFinalityProvider{}, expBlock: false},
		{msg: &bstypes.MsgSelectiveSlashingEvidence{}, expBlock: false},
		{msg: &bstypes.MsgUpdateParams{}, expBlock: false},
		{msg: &banktypes.MsgSend{}, expBlock: false},
	}

	for _, tc := range tests {
		typeURL := sdk.MsgTypeURL(tc.msg)
		t.Run(typeURL, func(t *testing.T) {
			require.Equal(t, tc.expBlock, IsBlocked(typeURL))
		})
	}
}

func TestCircuitBreakerBlocksWithoutConsultingCircuit(t *testing.T) {
	circuit := &mockCircuit{allowed: true}
	breaker := NewCircuitBreaker(circuit)

	allowed, err := breaker.IsAllowed(context.Background(), sdk.MsgTypeURL(&bstypes.MsgCreateBTCDelegation{}))
	require.NoError(t, err)
	require.False(t, allowed)
	require.Zero(t, circuit.calls)
}

func TestCircuitBreakerDelegates(t *testing.T) {
	typeURL := sdk.MsgTypeURL(&banktypes.MsgSend{})

	tests := []struct {
		name       string
		circuit    *mockCircuit
		expAllowed bool
		expErr     error
	}{
		{name: "circuit allows", circuit: &mockCircuit{allowed: true}, expAllowed: true},
		{name: "circuit disallows", circuit: &mockCircuit{allowed: false}, expAllowed: false},
		{name: "circuit errors", circuit: &mockCircuit{err: errors.New("boom")}, expErr: errors.New("boom")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			allowed, err := NewCircuitBreaker(tc.circuit).IsAllowed(context.Background(), typeURL)
			require.Equal(t, 1, tc.circuit.calls)
			if tc.expErr != nil {
				require.EqualError(t, err, tc.expErr.Error())
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expAllowed, allowed)
		})
	}
}

func TestAnteDecorator(t *testing.T) {
	send := &banktypes.MsgSend{}
	createDel := &bstypes.MsgCreateBTCDelegation{}

	nest := func(depth int, inner sdk.Msg) sdk.Msg {
		msg := inner
		for i := 0; i < depth; i++ {
			exec := authz.NewMsgExec(grantee, []sdk.Msg{msg})
			msg = &exec
		}
		return msg
	}

	tests := []struct {
		name   string
		msgs   []sdk.Msg
		expErr error
	}{
		{name: "no messages", msgs: nil},
		{name: "allowed message", msgs: []sdk.Msg{send}},
		{name: "allowed btcstaking message", msgs: []sdk.Msg{&bstypes.MsgBTCUndelegate{}}},
		{
			name:   "blocked message",
			msgs:   []sdk.Msg{createDel},
			expErr: errors.New("message type /babylon.btcstaking.v1.MsgCreateBTCDelegation is disabled: invalid request"),
		},
		{
			name:   "blocked message after an allowed one",
			msgs:   []sdk.Msg{send, &bstypes.MsgCreateFinalityProvider{}},
			expErr: errors.New("message type /babylon.btcstaking.v1.MsgCreateFinalityProvider is disabled: invalid request"),
		},
		{
			name:   "blocked message inside authz exec",
			msgs:   []sdk.Msg{nest(1, createDel)},
			expErr: errors.New("message type /babylon.btcstaking.v1.MsgCreateBTCDelegation is disabled: invalid request"),
		},
		{
			name:   "blocked message nested twice",
			msgs:   []sdk.Msg{nest(2, &bstypes.MsgBtcStakeExpand{})},
			expErr: errors.New("message type /babylon.btcstaking.v1.MsgBtcStakeExpand is disabled: invalid request"),
		},
		{name: "allowed message nested twice", msgs: []sdk.Msg{nest(2, send)}},
		{name: "allowed message nested five deep", msgs: []sdk.Msg{nest(5, send)}},
		{
			name:   "blocked message nested five deep",
			msgs:   []sdk.Msg{nest(5, createDel)},
			expErr: errors.New("message type /babylon.btcstaking.v1.MsgCreateBTCDelegation is disabled: invalid request"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			next := func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
				called = true
				return ctx, nil
			}

			_, actErr := NewAnteDecorator().AnteHandle(sdk.Context{}, mockTx{msgs: tc.msgs}, false, next)
			if tc.expErr != nil {
				require.EqualError(t, actErr, tc.expErr.Error())
				require.False(t, called)
				return
			}
			require.NoError(t, actErr)
			require.True(t, called)
		})
	}
}

type captureServer struct {
	sd *grpc.ServiceDesc
}

func (c *captureServer) RegisterService(sd *grpc.ServiceDesc, _ interface{}) { c.sd = sd }

// TestBlockedMethodsMatchTypeURLs keeps blockedMethods and typeURLs in step. The
// first drives route removal, the second drives the circuit breaker and the ante
// decorator, and a patch that updates one without the other would silently
// half-lift the block.
func TestBlockedMethodsMatchTypeURLs(t *testing.T) {
	methodToMsg := map[string]map[string]sdk.Msg{
		btcStakingMsgServiceName: {
			"CreateBTCDelegation":    &bstypes.MsgCreateBTCDelegation{},
			"BtcStakeExpand":         &bstypes.MsgBtcStakeExpand{},
			"CreateFinalityProvider": &bstypes.MsgCreateFinalityProvider{},
		},
	}

	require.Len(t, blockedMethods, len(methodToMsg))

	total := 0
	for service, methods := range methodToMsg {
		blocked := blockedMethods[service]
		require.Len(t, blocked, len(methods), "service %s", service)

		for method, msg := range methods {
			require.Contains(t, blocked, method, "method %s missing from blockedMethods", method)
			require.True(t, IsBlocked(sdk.MsgTypeURL(msg)), "%s missing from typeURLs", sdk.MsgTypeURL(msg))
		}
		total += len(methods)
	}

	require.Len(t, typeURLs, total)
}

// TestBlockedMethodsExistInServices fails if a release renames or drops one of
// the methods being filtered, which would otherwise silently restore the route.
func TestBlockedMethodsExistInServices(t *testing.T) {
	register := map[string]func(grpc1.Server){
		btcStakingMsgServiceName: func(s grpc1.Server) { bstypes.RegisterMsgServer(s, nil) },
	}

	for service, registerMsgServer := range register {
		capture := &captureServer{}
		registerMsgServer(capture)
		require.NotNil(t, capture.sd)
		require.Equal(t, service, capture.sd.ServiceName)

		declared := make(map[string]struct{}, len(capture.sd.Methods))
		for _, method := range capture.sd.Methods {
			declared[method.MethodName] = struct{}{}
		}

		for method := range blockedMethods[service] {
			require.Contains(t, declared, method, "%s no longer declares method %s", service, method)
		}
	}
}
