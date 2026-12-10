// Package blockedmsgs removes from the message router the messages that would
// bring new BTC stake or new finality providers into Babylon Genesis after the
// BTC staking sunset: MsgCreateBTCDelegation, MsgBtcStakeExpand and
// MsgCreateFinalityProvider. Unbonding, covenant signatures, inclusion proofs
// and finality provider management keep working so that existing stake can
// leave.
//
// The block is unconditional. No account, module or governance proposal can
// execute these messages while this package is wired in. Lifting the block
// needs a new binary.
//
// The package follows the one written for GHSA-r736-mfj4-4hj5, which removed
// the CosmWasm code upload messages the same way.
package blockedmsgs

import (
	"github.com/cosmos/cosmos-sdk/types/module"
	grpc1 "github.com/cosmos/gogoproto/grpc"
	"google.golang.org/grpc"
)

// btcStakingMsgServiceName is the gRPC service that carries the disabled methods.
const btcStakingMsgServiceName = "babylon.btcstaking.v1.Msg"

// blockedMethods names the gRPC methods dropped from the router, per service.
// TestBlockedMethodsExistInServices asserts the service still declares them.
var blockedMethods = map[string]map[string]struct{}{
	btcStakingMsgServiceName: {
		"CreateBTCDelegation":    {},
		"BtcStakeExpand":         {},
		"CreateFinalityProvider": {},
	},
}

// FilterConfigurator returns a module.Configurator that drops the disabled
// methods from any Msg service registered through it. A message with no handler
// is refused everywhere: baseapp in CheckTx, x/gov at proposal submission,
// x/authz at grant creation, authz.MsgExec, contracts and ICA at execution.
//
// This follows the pattern Babylon already uses for x/staking, described in
// x/epoching/README.md: the entire routing of x/staking is never registered so
// that CosmWasm or x/authz MsgExec cannot bypass the epoching validator set
// update. x/staking can drop its whole Msg service because every one of its
// messages has a wrapped replacement. x/btcstaking cannot, because six of its
// nine methods must keep working for stake to leave, so the service is
// registered with the disabled methods filtered out instead.
func FilterConfigurator(cfg module.Configurator) module.Configurator {
	return filteredConfigurator{Configurator: cfg}
}

type filteredConfigurator struct {
	module.Configurator
}

func (c filteredConfigurator) MsgServer() grpc1.Server {
	return filteredMsgServer{inner: c.Configurator.MsgServer()}
}

type filteredMsgServer struct {
	inner grpc1.Server
}

func (s filteredMsgServer) RegisterService(sd *grpc.ServiceDesc, ss interface{}) {
	blocked, found := blockedMethods[sd.ServiceName]
	if !found {
		s.inner.RegisterService(sd, ss)
		return
	}

	filtered := *sd
	filtered.Methods = make([]grpc.MethodDesc, 0, len(sd.Methods))
	for _, method := range sd.Methods {
		if _, isBlocked := blocked[method.MethodName]; isBlocked {
			continue
		}
		filtered.Methods = append(filtered.Methods, method)
	}

	s.inner.RegisterService(&filtered, ss)
}
