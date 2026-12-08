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
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/authz"

	bstypes "github.com/babylonlabs-io/babylon/v4/x/btcstaking/types"
)

// typeURLs are the message types that babylond refuses to execute.
var typeURLs = map[string]struct{}{
	sdk.MsgTypeURL(&bstypes.MsgCreateBTCDelegation{}):    {},
	sdk.MsgTypeURL(&bstypes.MsgBtcStakeExpand{}):         {},
	sdk.MsgTypeURL(&bstypes.MsgCreateFinalityProvider{}): {},
}

// IsBlocked reports whether the message type is disabled.
func IsBlocked(typeURL string) bool {
	_, found := typeURLs[typeURL]
	return found
}

// Circuit is the part of the x/circuit keeper that baseapp consults.
type Circuit interface {
	IsAllowed(ctx context.Context, typeURL string) (bool, error)
}

// CircuitBreaker denies the disabled message types and delegates every other
// decision to x/circuit. baseapp consults it inside the message service router,
// which is the single path taken by transactions, authz.MsgExec inner messages,
// governance proposal execution and the messages a contract emits.
type CircuitBreaker struct {
	circuit Circuit
}

// NewCircuitBreaker returns a CircuitBreaker that wraps the x/circuit keeper.
func NewCircuitBreaker(circuit Circuit) CircuitBreaker {
	return CircuitBreaker{circuit: circuit}
}

// IsAllowed implements baseapp.CircuitBreaker.
func (c CircuitBreaker) IsAllowed(ctx context.Context, typeURL string) (bool, error) {
	if IsBlocked(typeURL) {
		return false, nil
	}
	return c.circuit.IsAllowed(ctx, typeURL)
}

// AnteDecorator rejects a transaction that carries a disabled message so it
// never reaches a block. CircuitBreaker enforces the same block at execution
// time, which is what stops the messages a contract emits.
type AnteDecorator struct{}

// NewAnteDecorator creates a new AnteDecorator.
func NewAnteDecorator() AnteDecorator {
	return AnteDecorator{}
}

// AnteHandle implements sdk.AnteDecorator.
func (AnteDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if err := checkMsgs(tx.GetMsgs()); err != nil {
		return ctx, err
	}
	return next(ctx, tx, simulate)
}

// checkMsgs errors on the first disabled message, unwrapping authz.MsgExec.
func checkMsgs(msgs []sdk.Msg) error {
	for _, msg := range msgs {
		typeURL := sdk.MsgTypeURL(msg)
		if IsBlocked(typeURL) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "message type %s is disabled", typeURL)
		}

		exec, ok := msg.(*authz.MsgExec)
		if !ok {
			continue
		}

		inner, err := exec.GetMessages()
		if err != nil {
			return err
		}
		if err := checkMsgs(inner); err != nil {
			return err
		}
	}
	return nil
}
