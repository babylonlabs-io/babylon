package recoverylock

import (
	"context"
	"errors"

	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

const validatorPrefix = "bbnvaloper"

// EpochStaking guards the direct staking server used to execute the epoch queue.
// Epoching returns escrow before invoking this server, so a denied delegation
// or validator creation leaves the returned funds in the owner's account.
type EpochStaking struct {
	stakingtypes.MsgServer
	Config *Config
}

func (s EpochStaking) check(ctx context.Context, owner, prefix string) error {
	if s.Config == nil || !s.Config.active(sdk.UnwrapSDKContext(ctx)) {
		return nil
	}
	addr, err := address.NewBech32Codec(prefix).StringToBytes(owner)
	if err != nil {
		return err
	}
	if _, listed := s.Config.listed[string(addr)]; listed {
		return errors.New("queued staking operation is restricted by the recovery lock")
	}
	return nil
}

func (s EpochStaking) CreateValidator(ctx context.Context, msg *stakingtypes.MsgCreateValidator) (*stakingtypes.MsgCreateValidatorResponse, error) {
	if err := s.check(ctx, msg.ValidatorAddress, validatorPrefix); err != nil {
		return nil, err
	}
	return s.MsgServer.CreateValidator(ctx, msg)
}

func (s EpochStaking) EditValidator(ctx context.Context, msg *stakingtypes.MsgEditValidator) (*stakingtypes.MsgEditValidatorResponse, error) {
	if err := s.check(ctx, msg.ValidatorAddress, validatorPrefix); err != nil {
		return nil, err
	}
	return s.MsgServer.EditValidator(ctx, msg)
}

func (s EpochStaking) Delegate(ctx context.Context, msg *stakingtypes.MsgDelegate) (*stakingtypes.MsgDelegateResponse, error) {
	if err := s.check(ctx, msg.DelegatorAddress, accountPrefix); err != nil {
		return nil, err
	}
	return s.MsgServer.Delegate(ctx, msg)
}

func (s EpochStaking) BeginRedelegate(ctx context.Context, msg *stakingtypes.MsgBeginRedelegate) (*stakingtypes.MsgBeginRedelegateResponse, error) {
	if err := s.check(ctx, msg.DelegatorAddress, accountPrefix); err != nil {
		return nil, err
	}
	return s.MsgServer.BeginRedelegate(ctx, msg)
}

func (s EpochStaking) CancelUnbondingDelegation(ctx context.Context, msg *stakingtypes.MsgCancelUnbondingDelegation) (*stakingtypes.MsgCancelUnbondingDelegationResponse, error) {
	if err := s.check(ctx, msg.DelegatorAddress, accountPrefix); err != nil {
		return nil, err
	}
	return s.MsgServer.CancelUnbondingDelegation(ctx, msg)
}

func (c *Config) active(ctx sdk.Context) bool {
	return ctx.ChainID() == chainID && ctx.BlockHeight() >= c.ActivationHeight && ctx.BlockTime().Unix() < c.ExpiryTime
}
