package recoverylock

import (
	"bytes"
	"context"

	"cosmossdk.io/math"

	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// WithdrawAddrKeeper is the part of the distribution keeper the hooks need.
type WithdrawAddrKeeper interface {
	GetDelegatorWithdrawAddr(ctx context.Context, delAddr sdk.AccAddress) (sdk.AccAddress, error)
	DeleteDelegatorWithdrawAddr(ctx context.Context, delAddr, withdrawAddr sdk.AccAddress) error
}

// StakingHooks normalizes the recipient of automatic distribution payouts.
type StakingHooks struct {
	Config       *Config
	Distribution WithdrawAddrKeeper
}

var _ stakingtypes.StakingHooks = StakingHooks{}

// BeforeDelegationSharesModified resets an unsafe withdraw address before the
// distribution hook withdraws rewards.
func (h StakingHooks) BeforeDelegationSharesModified(ctx context.Context, del sdk.AccAddress, _ sdk.ValAddress) error {
	return h.reset(ctx, del)
}

// BeforeDelegationRemoved does the same in case a later hook withdraws there.
func (h StakingHooks) BeforeDelegationRemoved(ctx context.Context, del sdk.AccAddress, _ sdk.ValAddress) error {
	return h.reset(ctx, del)
}

func (StakingHooks) AfterValidatorCreated(context.Context, sdk.ValAddress) error   { return nil }
func (StakingHooks) BeforeValidatorModified(context.Context, sdk.ValAddress) error { return nil }

// AfterValidatorRemoved resets an unsafe withdraw address of a listed
// operator first: the distribution hook force-withdraws the removed
// validator's commission to the withdraw address of the operator account
// sdk.AccAddress(valAddr), so the commission lands in the wallet.
func (h StakingHooks) AfterValidatorRemoved(ctx context.Context, _ sdk.ConsAddress, val sdk.ValAddress) error {
	return h.reset(ctx, sdk.AccAddress(val))
}

func (StakingHooks) AfterValidatorBonded(context.Context, sdk.ConsAddress, sdk.ValAddress) error {
	return nil
}

func (StakingHooks) AfterValidatorBeginUnbonding(context.Context, sdk.ConsAddress, sdk.ValAddress) error {
	return nil
}

func (StakingHooks) BeforeDelegationCreated(context.Context, sdk.AccAddress, sdk.ValAddress) error {
	return nil
}

func (StakingHooks) AfterDelegationModified(context.Context, sdk.AccAddress, sdk.ValAddress) error {
	return nil
}

func (StakingHooks) BeforeValidatorSlashed(context.Context, sdk.ValAddress, math.LegacyDec) error {
	return nil
}
func (StakingHooks) AfterUnbondingInitiated(context.Context, uint64) error { return nil }

func (h StakingHooks) reset(ctx context.Context, del sdk.AccAddress) error {
	sctx := sdk.UnwrapSDKContext(ctx)
	if h.Config == nil || !h.Config.active(sctx) {
		return nil
	}
	if _, listed := h.Config.listed[string(del)]; !listed {
		return nil
	}
	w, err := h.Distribution.GetDelegatorWithdrawAddr(ctx, del)
	if err != nil {
		return err
	}
	if bytes.Equal(w, del) || bytes.Equal(w, h.Config.recovery) {
		return nil
	}
	return h.Distribution.DeleteDelegatorWithdrawAddr(ctx, del, w)
}
