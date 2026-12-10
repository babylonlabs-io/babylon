package recoverylock_test

import (
	"math/rand"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	"github.com/babylonlabs-io/babylon/v4/app/recoverylock"
	testhelper "github.com/babylonlabs-io/babylon/v4/testutil/helper"
	"github.com/babylonlabs-io/babylon/v4/x/epoching"
	epochkeeper "github.com/babylonlabs-io/babylon/v4/x/epoching/keeper"
	epochtypes "github.com/babylonlabs-io/babylon/v4/x/epoching/types"
)

func TestEpochEndReturnsListedDelegationEscrow(t *testing.T) {
	helper := testhelper.NewHelper(t)
	ctx, err := helper.ApplyEmptyBlockWithVoteExtension(rand.New(rand.NewSource(1)))
	require.NoError(t, err)
	app := helper.App
	owner := helper.GenAccs[0].GetAddress()
	validators, err := app.StakingKeeper.GetValidators(ctx, 1)
	require.NoError(t, err)
	require.Len(t, validators, 1)
	operator := validators[0].OperatorAddress
	validator, err := sdk.ValAddressFromBech32(operator)
	require.NoError(t, err)
	delegation, err := app.StakingKeeper.GetDelegation(ctx, owner, validator)
	require.NoError(t, err)

	pool := app.AccountKeeper.GetModuleAddress(epochtypes.DelegatePoolModuleName)
	initial := app.BankKeeper.GetBalance(ctx, owner, appparams.DefaultBondDenom)
	initialPool := app.BankKeeper.GetBalance(ctx, pool, appparams.DefaultBondDenom)
	amount := sdk.NewInt64Coin(appparams.DefaultBondDenom, 100000)
	queueServer := epochkeeper.NewMsgServerImpl(app.EpochingKeeper)
	_, err = queueServer.WrappedDelegate(ctx, epochtypes.NewMsgWrappedDelegate(
		stakingtypes.NewMsgDelegate(owner.String(), operator, amount),
	))
	require.NoError(t, err)
	require.Len(t, app.EpochingKeeper.GetCurrentEpochMsgs(ctx), 1)
	require.True(t, app.BankKeeper.GetBalance(ctx, pool, appparams.DefaultBondDenom).IsEqual(initialPool.Add(amount)))

	end := int64(app.EpochingKeeper.GetEpoch(ctx).GetLastBlockHeight())
	blockTime := ctx.BlockTime().Add(time.Hour)
	config := recoverylock.ConfigForEpochTesting(owner, end, blockTime.Add(time.Hour).Unix())
	guarded := epochkeeper.NewKeeper(
		app.AppCodec(),
		runtime.NewKVStoreService(app.GetKey(epochtypes.StoreKey)),
		app.BankKeeper,
		app.StakingKeeper,
		recoverylock.EpochStaking{MsgServer: stakingkeeper.NewMsgServerImpl(app.StakingKeeper), Config: config},
		app.AccountKeeper.GetModuleAddress("gov").String(),
	)

	info := ctx.HeaderInfo()
	info.ChainID, info.Height, info.Time = "bbn-1", end, blockTime
	ctx = ctx.WithChainID(info.ChainID).WithBlockHeight(end).WithBlockTime(blockTime).
		WithHeaderInfo(info).WithEventManager(sdk.NewEventManager())
	_, err = epoching.EndBlocker(ctx, guarded)
	require.NoError(t, err)
	require.True(t, app.BankKeeper.GetBalance(ctx, owner, appparams.DefaultBondDenom).IsEqual(initial))
	require.True(t, app.BankKeeper.GetBalance(ctx, pool, appparams.DefaultBondDenom).IsEqual(initialPool))
	after, err := app.StakingKeeper.GetDelegation(ctx, owner, validator)
	require.NoError(t, err)
	require.True(t, delegation.Shares.Equal(after.Shares))
}
