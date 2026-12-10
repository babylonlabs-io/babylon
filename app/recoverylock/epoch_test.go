package recoverylock

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
)

type epochRecorder struct {
	stakingtypes.MsgServer
	delegated   bool
	undelegated bool
}

func (r *epochRecorder) Delegate(context.Context, *stakingtypes.MsgDelegate) (*stakingtypes.MsgDelegateResponse, error) {
	r.delegated = true
	return &stakingtypes.MsgDelegateResponse{}, nil
}

func (r *epochRecorder) Undelegate(context.Context, *stakingtypes.MsgUndelegate) (*stakingtypes.MsgUndelegateResponse, error) {
	r.undelegated = true
	return &stakingtypes.MsgUndelegateResponse{}, nil
}

func TestEpochStakingWindow(t *testing.T) {
	require.Equal(t, appparams.Bech32PrefixValAddr, validatorPrefix)
	listed := bytes.Repeat([]byte{1}, 20)
	unlisted := bytes.Repeat([]byte{2}, 20)
	accCodec := address.NewBech32Codec(accountPrefix)
	owner, err := accCodec.BytesToString(listed)
	require.NoError(t, err)
	other, err := accCodec.BytesToString(unlisted)
	require.NoError(t, err)
	operator, err := address.NewBech32Codec(validatorPrefix).BytesToString(listed)
	require.NoError(t, err)

	next := &epochRecorder{}
	server := EpochStaking{
		MsgServer: next,
		Config: &Config{
			params: params{ActivationHeight: 10, ExpiryTime: 50},
			listed: map[string]struct{}{string(listed): {}},
		},
	}
	ctx := sdk.Context{}.WithChainID(chainID).WithBlockHeight(10).WithBlockTime(time.Unix(49, 0))

	_, err = server.Delegate(ctx, &stakingtypes.MsgDelegate{DelegatorAddress: owner})
	require.Error(t, err)
	require.False(t, next.delegated)
	_, err = server.BeginRedelegate(ctx, &stakingtypes.MsgBeginRedelegate{DelegatorAddress: owner})
	require.Error(t, err)
	_, err = server.CancelUnbondingDelegation(ctx, &stakingtypes.MsgCancelUnbondingDelegation{DelegatorAddress: owner})
	require.Error(t, err)
	_, err = server.CreateValidator(ctx, &stakingtypes.MsgCreateValidator{ValidatorAddress: operator})
	require.Error(t, err)
	_, err = server.EditValidator(ctx, &stakingtypes.MsgEditValidator{ValidatorAddress: operator})
	require.Error(t, err)

	_, err = server.Undelegate(ctx, &stakingtypes.MsgUndelegate{DelegatorAddress: owner})
	require.NoError(t, err)
	require.True(t, next.undelegated)
	_, err = server.Delegate(ctx, &stakingtypes.MsgDelegate{DelegatorAddress: other})
	require.NoError(t, err)
	require.True(t, next.delegated)

	for _, outside := range []sdk.Context{
		ctx.WithBlockHeight(9), ctx.WithBlockTime(time.Unix(50, 0)), ctx.WithChainID("other"),
	} {
		next.delegated = false
		_, err = server.Delegate(outside, &stakingtypes.MsgDelegate{DelegatorAddress: owner})
		require.NoError(t, err)
		require.True(t, next.delegated)
	}
}
