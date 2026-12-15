package keeper_test

import (
	"math/rand"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	"github.com/babylonlabs-io/babylon/v4/testutil/datagen"
	testkeeper "github.com/babylonlabs-io/babylon/v4/testutil/keeper"
	"github.com/babylonlabs-io/babylon/v4/x/incentive/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
)

var (
	feeCollectorAcc = authtypes.NewEmptyModuleAccount(authtypes.FeeCollectorName)
	fees            = sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(10000)))
)

func FuzzInterceptFeeCollector(f *testing.F) {
	datagen.AddRandomSeedsToFuzzer(f, 10)
	f.Fuzz(func(t *testing.T, seed int64) {
		r := rand.New(rand.NewSource(seed))

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		// mock bank keeper
		bankKeeper := types.NewMockBankKeeper(ctrl)
		bankKeeper.EXPECT().GetAllBalances(gomock.Any(), feeCollectorAcc.GetAddress()).Return(fees).Times(1)

		// mock account keeper
		accountKeeper := types.NewMockAccountKeeper(ctrl)
		accountKeeper.EXPECT().GetModuleAccount(gomock.Any(), authtypes.FeeCollectorName).Return(feeCollectorAcc).Times(1)

		// mock epoching keeper
		epochingKeeper := types.NewMockEpochingKeeper(ctrl)

		k, ctx := testkeeper.IncentiveKeeper(t, bankKeeper, accountKeeper, epochingKeeper, nil)
		height := datagen.RandomInt(r, 1000)
		ctx = datagen.WithCtxHeight(ctx, height)

		// mock (thus ensure) that fees with the exact portion is intercepted
		// NOTE: if the actual fees are different from feesForIncentive the test will fail
		params := k.GetParams(ctx)
		feesForBTCStaking := types.GetCoinsPortion(fees, params.TotalPortion())

		bankKeeper.EXPECT().SendCoinsFromModuleToModule(gomock.Any(), gomock.Eq(authtypes.FeeCollectorName), gomock.Eq(types.ModuleName), gomock.Eq(feesForBTCStaking)).Times(1)

		// handle coins in fee collector
		k.HandleCoinsInFeeCollector(ctx)

		// assert correctness of BTC staking gauge at height
		btcStakingFee := types.GetCoinsPortion(fees, params.BTCStakingPortion())
		btcStakingGauge := k.GetBTCStakingGauge(ctx, height)
		require.NotNil(t, btcStakingGauge)
		require.Equal(t, btcStakingFee, btcStakingGauge.Coins)
	})
}

// TestInterceptFeeCollectorZeroPortions: once both portions are zero no coin
// leaves the fee collector and no gauge is stored, so the sunset does not add
// an empty gauge per block
func TestInterceptFeeCollectorZeroPortions(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	bankKeeper := types.NewMockBankKeeper(ctrl)
	bankKeeper.EXPECT().GetAllBalances(gomock.Any(), feeCollectorAcc.GetAddress()).Return(fees).Times(1)
	accountKeeper := types.NewMockAccountKeeper(ctrl)
	accountKeeper.EXPECT().GetModuleAccount(gomock.Any(), authtypes.FeeCollectorName).Return(feeCollectorAcc).Times(1)
	epochingKeeper := types.NewMockEpochingKeeper(ctrl)

	k, ctx := testkeeper.IncentiveKeeper(t, bankKeeper, accountKeeper, epochingKeeper, nil)
	height := uint64(100)
	ctx = datagen.WithCtxHeight(ctx, height)

	params := k.GetParams(ctx)
	params.BtcStakingPortion = sdkmath.LegacyZeroDec()
	params.FpPortion = sdkmath.LegacyZeroDec()
	require.NoError(t, k.SetParams(ctx, params))

	// no SendCoinsFromModuleToModule is expected on the bank mock
	k.HandleCoinsInFeeCollector(ctx)
	require.Nil(t, k.GetBTCStakingGauge(ctx, height))
	require.Nil(t, k.GetFPDirectGauge(ctx, height))
}

func TestInterceptFeeCollectorWithSmallAmount(t *testing.T) {
	r := rand.New(rand.NewSource(time.Now().Unix()))

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	smallFee := sdk.NewCoins(
		sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(1)),
		sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(10000)),
	)

	// mock bank keeper
	bankKeeper := types.NewMockBankKeeper(ctrl)
	bankKeeper.EXPECT().GetAllBalances(gomock.Any(), feeCollectorAcc.GetAddress()).Return(smallFee).Times(1)

	// mock account keeper
	accountKeeper := types.NewMockAccountKeeper(ctrl)
	accountKeeper.EXPECT().GetModuleAccount(gomock.Any(), authtypes.FeeCollectorName).Return(feeCollectorAcc).Times(1)

	// mock epoching keeper
	epochingKeeper := types.NewMockEpochingKeeper(ctrl)

	keeper, ctx := testkeeper.IncentiveKeeper(t, bankKeeper, accountKeeper, epochingKeeper, nil)
	height := datagen.RandomInt(r, 1000)
	ctx = datagen.WithCtxHeight(ctx, height)

	// mock (thus ensure) that fees with the exact portion is intercepted
	// NOTE: if the actual fees are different from feesForIncentive the test will fail
	params := keeper.GetParams(ctx)
	feesForBTCStaking := types.GetCoinsPortion(smallFee, params.BTCStakingPortion())
	fpDirectRwds := types.GetCoinsPortion(smallFee, params.FpPortion)
	totalCoinsForIncentive := feesForBTCStaking.Add(fpDirectRwds...)
	bankKeeper.EXPECT().SendCoinsFromModuleToModule(gomock.Any(), gomock.Eq(authtypes.FeeCollectorName), gomock.Eq(types.ModuleName), gomock.Eq(totalCoinsForIncentive)).Times(1)

	// handle coins in fee collector
	keeper.HandleCoinsInFeeCollector(ctx)

	// assert correctness of BTC staking gauge at height
	btcStakingFee := types.GetCoinsPortion(smallFee, params.BTCStakingPortion())
	btcStakingGauge := keeper.GetBTCStakingGauge(ctx, height)
	require.NotNil(t, btcStakingGauge)
	require.Equal(t, btcStakingFee, btcStakingGauge.Coins)
}
