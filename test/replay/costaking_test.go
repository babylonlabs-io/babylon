package replay

import (
	"bytes"
	"math/rand"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/babylonlabs-io/babylon/v4/test/e2e/util"
	costktypes "github.com/babylonlabs-io/babylon/v4/x/costaking/types"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	distkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	disttypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stktypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/stretchr/testify/require"
)

var zeroInt = sdkmath.ZeroInt()

// TestCostakingValidatorDirectRewards tests the intercept_fee_collector logic
// by generating blocks and verifying that validators receive direct rewards from both
// minted tokens and existing fee collector balance
func TestCostakingValidatorDirectRewards(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	// Get necessary keepers
	costakingK := d.App.CostakingKeeper
	distributionK := d.App.DistrKeeper
	stakingK := d.App.StakingKeeper
	bankK := d.App.BankKeeper

	ctx := d.Ctx()

	// Get all validators to check their commissions
	validators, err := stakingK.GetAllValidators(ctx)
	require.NoError(t, err)
	require.Len(t, validators, 1, "should have one validator")

	// First, withdraw all existing validator commission and rewards to start with clean state
	for _, validator := range validators {
		valAddr, err := sdk.ValAddressFromBech32(validator.OperatorAddress)
		require.NoError(t, err)

		// Withdraw validator commission
		_, err = distributionK.WithdrawValidatorCommission(ctx, valAddr)
		if err != nil {
			require.ErrorContains(t, err, disttypes.ErrNoValidatorCommission.Error())
		}

		// Withdraw delegator rewards (if any self-delegation exists)
		delAddr := sdk.AccAddress(valAddr)
		_, err = distributionK.WithdrawDelegationRewards(ctx, delAddr, valAddr)
		require.NoError(t, err)
	}

	// Verify validators have zero outstanding rewards and commission after withdrawal
	for _, validator := range validators {
		valAddr, err := sdk.ValAddressFromBech32(validator.OperatorAddress)
		require.NoError(t, err)

		// Check outstanding rewards are zero or minimal
		rewards, err := distributionK.GetValidatorOutstandingRewards(ctx, valAddr)
		require.NoError(t, err)
		require.Empty(t, rewards.Rewards)

		// Check commission is zero or minimal
		commission, err := distributionK.GetValidatorAccumulatedCommission(ctx, valAddr)
		require.NoError(t, err)
		require.Empty(t, commission.Commission)
	}

	feeCollectorAddr := d.App.AccountKeeper.GetModuleAddress("fee_collector")
	distrModuleAddr := d.App.AccountKeeper.GetModuleAddress(disttypes.ModuleName)

	// Get initial costaking module balance
	costakingModuleAddr := d.App.AccountKeeper.GetModuleAddress("costaking")
	initialCostakingBalance := bankK.GetAllBalances(ctx, costakingModuleAddr)

	// Add some existing fees to fee collector (simulating accumulated transaction fees)
	existingFees := sdk.NewCoins(sdk.NewCoin("ubbn", sdkmath.NewInt(50000000))) // 50 BBN
	err = bankK.MintCoins(ctx, "mint", existingFees)
	require.NoError(t, err)
	err = bankK.SendCoinsFromModuleToModule(ctx, "mint", "fee_collector", existingFees)
	require.NoError(t, err)

	// Record fee collector balance before block generation
	preBlockFeeCollectorBalance := bankK.GetAllBalances(ctx, feeCollectorAddr)

	// Generate a new block - this will trigger:
	// 1. Minting new tokens (added to fee collector)
	// 2. BeginBlock -> HandleCoinsInFeeCollector
	// 3. Distribution of fees according to ValidatorsPortion and CostakingPortion
	d.GenerateNewBlockAssertExecutionSuccess()

	// Get new context after block generation
	ctx = d.Ctx()

	// Check final balances and rewards
	finalFeeCollectorBalance := bankK.GetAllBalances(ctx, feeCollectorAddr)
	finalCostakingBalance := bankK.GetAllBalances(ctx, costakingModuleAddr)

	// all fee collector balance is distributed
	require.True(t, finalFeeCollectorBalance.IsZero(), "Expected all fee collector balance to be distributed, but got: %s", finalFeeCollectorBalance.String())

	distQuerier := distkeeper.NewQuerier(distributionK)
	// Get costaking parameters
	params := costakingK.GetParams(ctx)
	// calculate expected validator commission based on params
	preBlockFCBal := sdk.NewDecCoinsFromCoins(preBlockFeeCollectorBalance...)
	// There's only one validator, so the extra commission goes to that one
	expValComm := preBlockFCBal.MulDecTruncate(params.ValidatorsPortion)
	require.True(t, expValComm.IsAllPositive(), "Expected positive validator commission, got: %s", expValComm.String())
	// Check that validators received commission after block generation
	for _, validator := range validators {
		valAddr, err := sdk.ValAddressFromBech32(validator.OperatorAddress)
		require.NoError(t, err)

		// Withdraw commission after block generation
		commissionRewards, err := distributionK.WithdrawValidatorCommission(ctx, valAddr)
		if err != nil {
			t.Logf("No commission to withdraw for validator %s after block: %v", validator.OperatorAddress, err)
			continue
		}

		// Check that withdrawn commission is at least the expected amount
		diff := sdk.NewDecCoinsFromCoins(commissionRewards...).Sub(expValComm)
		require.True(t, diff.IsAllPositive(), diff.String())

		// Check that there're some outstanding rewards for delegator
		delAddr := sdk.AccAddress(valAddr)
		rewards, err := distQuerier.DelegationRewards(ctx, &disttypes.QueryDelegationRewardsRequest{
			DelegatorAddress: delAddr.String(),
			ValidatorAddress: valAddr.String(),
		})
		require.NoError(t, err)
		require.NotNil(t, rewards)
		require.True(t, rewards.Rewards.IsAllPositive(), "Expected some delegator rewards, got: %s", rewards.Rewards.String())

		// distribution module should only have the remaining rewards
		// and community pool funds
		feePool, err := distributionK.FeePool.Get(ctx)
		require.NoError(t, err)
		distModBalance := bankK.GetAllBalances(ctx, distrModuleAddr)
		distModDecCoins := sdk.NewDecCoinsFromCoins(distModBalance...)
		diffCoins, _ := distModDecCoins.Sub(rewards.Rewards).Sub(feePool.CommunityPool).TruncateDecimal()
		require.True(t, diffCoins.IsZero(), diffCoins.String())
	}

	// Verify that costaking module balance increased
	costakingIncrease := finalCostakingBalance.Sub(initialCostakingBalance...)
	require.True(t, costakingIncrease.IsAllPositive())
}

// TestCostakingBabyBondUnbondAllBondAgain creates one baby delegation it unbonds in the same block
// and bond it again with an different value all in the same block
func TestCostakingBabyBondUnbondAllBondAgain(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	stkK, costkK := d.App.StakingKeeper, d.App.CostakingKeeper

	params := costkK.GetParams(d.Ctx())
	require.Equal(t, params, costktypes.DefaultParams())

	// Get all validators to check their commissions
	validators, err := stkK.GetAllValidators(d.Ctx())
	require.NoError(d.t, err)
	val := validators[0]
	valAddr := sdk.MustValAddressFromBech32(val.OperatorAddress)

	delegators := d.CreateNStakerAccounts(1)
	del1 := delegators[0]
	del1BabyDelegatedAmt := sdkmath.NewInt(20_000000)

	d.MintNativeTo(del1.Address(), 100_000000)
	d.TxWrappedDelegate(del1.SenderInfo, valAddr.String(), del1BabyDelegatedAmt)
	d.GenerateNewBlockAssertExecutionSuccess()

	// gets the current rewards prior to the end of epoch as it will be starting point
	rwd, err := costkK.GetCurrentRewards(d.Ctx())
	require.NoError(t, err)

	// goes until end of epoch
	d.ProgressTillFirstBlockTheNextEpoch()

	// confirms that baby delegation was done properly
	del, err := stkK.GetDelegation(d.Ctx(), del1.Address(), valAddr)
	require.NoError(t, err)
	require.Equal(t, del.DelegatorAddress, del1.Address().String())

	// check that baby delegation reached costaking
	zero := sdkmath.ZeroInt()
	d.CheckCostakerRewards(del1.Address(), del1BabyDelegatedAmt, zero, zero, rwd.Period)

	d.TxWrappedUndelegate(del1.SenderInfo, valAddr.String(), del1BabyDelegatedAmt)

	del1BabyDelegatedAmtAgain := sdkmath.NewInt(35_000000)
	d.TxWrappedDelegate(del1.SenderInfo, valAddr.String(), del1BabyDelegatedAmtAgain)

	d.ProgressTillFirstBlockTheNextEpoch()

	// confirms that baby delegation is still there
	del, err = stkK.GetDelegation(d.Ctx(), del1.Address(), valAddr)
	require.NoError(t, err)
	require.Equal(t, del.DelegatorAddress, del1.Address().String())
	require.Equal(t, del.Shares.TruncateInt().String(), del1BabyDelegatedAmtAgain.String())

	// verify that the amount of active baby is the second amount staked
	d.CheckCostakerRewards(del1.Address(), del1BabyDelegatedAmtAgain, zero, zero, rwd.Period)
	// period doesn't change as the delegator has zero score
}

// TestBabyCoStaking creates 2 validators and jails one
// Performs delegations to the jailed validator and makes corresponding checks
func TestBabyCoStaking(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	stkK, costkK, slashK := d.App.StakingKeeper, d.App.CostakingKeeper, d.App.SlashingKeeper
	maxVals := 3
	d.StakingUpdateParams(uint32(maxVals))

	validators, err := stkK.GetAllValidators(d.Ctx())
	require.NoError(d.t, err)
	require.Len(d.t, validators, 1, "There should be exactly one validator in the test setup")
	val1 := validators[0]

	// get val1 self delegation
	val1ValAddr := sdk.MustValAddressFromBech32(val1.OperatorAddress)
	val1AccAddr := sdk.AccAddress(val1ValAddr)
	val1Dels, err := stkK.GetValidatorDelegations(d.Ctx(), val1ValAddr)
	require.NoError(d.t, err)
	require.Len(d.t, val1Dels, 1, "There should be exactly one delegation for the initial validator")
	require.Equal(d.t, val1Dels[0].DelegatorAddress, val1AccAddr.String(), "The delegation should be the self-delegation of the initial validator")
	val1SelfDelAmt := val1Dels[0].Shares.TruncateInt()

	currentRwdPeriod := uint64(1)
	d.CheckCostakerRewards(val1AccAddr, val1SelfDelAmt, zeroInt, zeroInt, currentRwdPeriod)

	delegators := d.CreateNStakerAccounts(11)
	val2Oper := delegators[0]
	del2 := delegators[1]
	del3 := delegators[2]
	del4 := delegators[3]
	del5 := delegators[4]
	del6 := delegators[5]
	del7 := delegators[6]
	val3Oper := delegators[7]
	val4Oper := delegators[8]
	val5Oper := delegators[9]
	val6Oper := delegators[10]

	d.BankSendNativeFromSender(val2Oper.Address(), 1000_000000)
	d.BankSendNativeFromSender(val6Oper.Address(), 1000_000000)

	// Create a new validator
	newValSelfDelegatedAmt := sdkmath.NewInt(10_000000)
	d.TxCreateValidator(val2Oper.SenderInfo, newValSelfDelegatedAmt)

	otherValSelfDelegatedAmt := sdkmath.NewInt(1_000000)
	for i, val := range []*Staker{val3Oper, val4Oper, val5Oper} {
		d.BankSendNativeFromSender(val.Address(), 1000_000000)
		d.TxCreateValidator(val.SenderInfo, otherValSelfDelegatedAmt.AddRaw(int64(i)*1_000000))
	}

	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// Check if new validator is in the list
	validators, err = stkK.GetAllValidators(d.Ctx())
	require.NoError(d.t, err)
	require.Len(d.t, validators, 5, "There should be exactly five validators in the test setup")
	var val2, val4, val5 stktypes.Validator
	for _, v := range validators {
		valAddrBz := sdk.MustValAddressFromBech32(v.OperatorAddress)
		if bytes.Equal(valAddrBz.Bytes(), val2Oper.Address().Bytes()) {
			val2 = v
		}
		if bytes.Equal(valAddrBz.Bytes(), val4Oper.Address().Bytes()) {
			val4 = v
		}
		if bytes.Equal(valAddrBz.Bytes(), val5Oper.Address().Bytes()) {
			val5 = v
		}
	}
	require.True(t, val2.IsBonded(), "New validator should be in Bonded status")

	val2Addr := sdk.MustValAddressFromBech32(val2.OperatorAddress)
	val4Addr := sdk.MustValAddressFromBech32(val4.OperatorAddress)
	val5Addr := sdk.MustValAddressFromBech32(val5.OperatorAddress)
	d.AreValsInActiveSet(maxVals, val2Addr, val5Addr)

	// new validators should have a costaker tracker created with the self delegation
	d.CheckCostakerRewards(val2Oper.Address(), newValSelfDelegatedAmt, zeroInt, zeroInt, currentRwdPeriod)
	d.CheckCostakerRewards(val5Oper.Address(), otherValSelfDelegatedAmt.AddRaw(2*1_000000), zeroInt, zeroInt, currentRwdPeriod)

	// Others validators outside the active set should not have a costaker tracker created
	_, err = costkK.GetCostakerRewards(d.Ctx(), val3Oper.Address())
	require.ErrorContains(t, err, "not found")
	_, err = costkK.GetCostakerRewards(d.Ctx(), val4Oper.Address())
	require.ErrorContains(t, err, "not found")

	// delegate to new validator (val2)
	del3BabyDelegatedAmtBeforeJailing := sdkmath.NewInt(1_000000)
	d.TxWrappedDelegate(del3.SenderInfo, val2.OperatorAddress, del3BabyDelegatedAmtBeforeJailing)

	del4BabyDelegatedAmt := sdkmath.NewInt(2_000000)
	d.TxWrappedDelegate(del4.SenderInfo, val2.OperatorAddress, del4BabyDelegatedAmt)

	del5BabyDelegatedAmt := sdkmath.NewInt(1_000000)
	d.TxWrappedDelegate(del5.SenderInfo, val2.OperatorAddress, del5BabyDelegatedAmt)

	del6BabyDelegatedAmt := sdkmath.NewInt(1_000000)
	d.TxWrappedDelegate(del6.SenderInfo, val2.OperatorAddress, del6BabyDelegatedAmt)

	del7BabyDelegatedAmt := sdkmath.NewInt(1_000000)
	d.TxWrappedDelegate(del7.SenderInfo, val2.OperatorAddress, del7BabyDelegatedAmt)

	// partial undelegate from val5 (currently in active set) to make it inactive
	// val4 should take its place in the active set
	partialUnbondVal5 := sdkmath.NewInt(3 * 1_000000)
	d.TxWrappedUndelegate(val5Oper.SenderInfo, val5.OperatorAddress, partialUnbondVal5)

	// make a delegation to val4 (currently not in active set but will become active after val5 partial unbonding)
	val4DelAmt := sdkmath.NewInt(1_000000)
	d.TxWrappedDelegate(val4Oper.SenderInfo, val4.OperatorAddress, val4DelAmt)

	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// check costaking trackers are created accordingly
	d.CheckCostakerRewards(del3.Address(), del3BabyDelegatedAmtBeforeJailing, zeroInt, zeroInt, currentRwdPeriod)
	d.CheckCostakerRewards(del4.Address(), del4BabyDelegatedAmt, zeroInt, zeroInt, currentRwdPeriod)
	d.CheckCostakerRewards(del5.Address(), del5BabyDelegatedAmt, zeroInt, zeroInt, currentRwdPeriod)
	d.CheckCostakerRewards(del6.Address(), del6BabyDelegatedAmt, zeroInt, zeroInt, currentRwdPeriod)

	// Check that val5 dropped from the active set and val4 entered
	valset := d.AreValsInActiveSet(maxVals, val2Addr, val4Addr)
	require.False(t, isValidatorInValset(valset, sdk.MustValAddressFromBech32(val5.OperatorAddress)), "Validator 5 should not be in the validator set")

	// Check that val5 co-staker tracker is zeroed
	d.ZeroCostakerRewards(val5Oper.Address())

	// Check that val4 co-staker tracker is created with self delegation amount
	d.CheckCostakerRewards(val4Oper.Address(), otherValSelfDelegatedAmt.AddRaw(1_000000).Add(val4DelAmt), zeroInt, zeroInt, currentRwdPeriod)

	// validator 6 is the one that will receive a slashed redelegation and drop active set
	val6SelfDelegatedAmt := sdkmath.NewInt(20_000000)
	val6Addr := sdk.ValAddress(val6Oper.SenderInfo.Address())

	// Produce new blocks till new validator gets jailed for missing blocks
	var height int64
	jailedHeight := int64(0) // height at which the validator gets jailed (determined dynamically) ≃ 101
	for jailedHeight == 0 {
		// begin a redelgation from val2 to val1 one block before jailing

		// create a validator that enters the active set (destination of redelegation to be slashed)
		// create validator epoch before so it is active on the redelegation epoch
		if height == 80 {
			d.TxCreateValidator(val6Oper.SenderInfo, val6SelfDelegatedAmt)
		}

		if height == 100 {
			// On slashing due to downtime, the SlashRedelegation func is called
			// Redelegate to a validator that will remain active
			// redelegate to a validator that will drop active set (due to unbonding) on same epoch that jailing is processed
			d.TxWrappedBeginRedelegate(del6.SenderInfo, val2.OperatorAddress, val1.OperatorAddress, del6BabyDelegatedAmt)
			d.AreValsInActiveSet(maxVals, val6Addr) // Check that the val6 is in active set
			val6, err := stkK.GetValidator(d.Ctx(), val6Addr)
			require.NoError(t, err)
			require.True(t, val6.IsBonded(), "Validator 6 should be in Bonded status")

			// redelegate to val6
			d.TxWrappedBeginRedelegate(del7.SenderInfo, val2.OperatorAddress, val6Addr.String(), del7BabyDelegatedAmt)
		}
		d.GenerateNewBlockAssertExecutionSuccess()
		height = d.Ctx().BlockHeight()
		val2, err := stkK.GetValidator(d.Ctx(), val2Addr)
		require.NoError(t, err)
		if val2.Jailed {
			jailedHeight = height
			// val2 is jailed, it is active in current valset, once epoch ends it will leave
			d.AreValsInActiveSet(maxVals, val2Addr)
		}
	}

	val2, err = stkK.GetValidator(d.Ctx(), val2Addr)
	require.NoError(t, err)
	require.True(t, val2.Jailed)

	// Redelegation msg made it to the last epoch block, so it is processed
	// And the redelegation is slashed, so the tracker should be updated accordingly
	_, err = stkK.GetDelegation(d.Ctx(), del6.Address(), val2Addr)
	require.EqualError(d.t, err, stktypes.ErrNoDelegation.Error())

	del6Delegation, err := stkK.GetDelegation(d.Ctx(), del6.Address(), val1ValAddr)
	require.NoError(d.t, err)

	val1, err = stkK.GetValidator(d.Ctx(), val1ValAddr)
	require.NoError(d.t, err)
	del6AmtAfterSlashing := val1.TokensFromShares(del6Delegation.Shares).TruncateInt()

	d.CheckCostakerRewardsInPointOnePercentMargin(del6.Address(), del6AmtAfterSlashing, zeroInt, zeroInt)

	_, err = stkK.GetDelegation(d.Ctx(), del7.Address(), val2Addr)
	require.EqualError(d.t, err, stktypes.ErrNoDelegation.Error())

	del7Delegation, err := stkK.GetDelegation(d.Ctx(), del7.Address(), val6Addr)
	require.NoError(d.t, err)

	val6, err := stkK.GetValidator(d.Ctx(), val6Addr)
	require.NoError(d.t, err)
	del7AmtAfterSlashing := val6.TokensFromShares(del7Delegation.Shares).TruncateInt()

	d.CheckCostakerRewardsInPointOnePercentMargin(del7.Address(), del7AmtAfterSlashing, zeroInt, zeroInt)

	// =================================================
	// OPERATIONS ON SAME EPOCH THAT VALIDATOR IS JAILED
	// =================================================
	val2, err = stkK.GetValidator(d.Ctx(), val2Addr)
	require.NoError(d.t, err)

	// Make a NEW delegation to validator
	del2BabyDelegatedAmt := sdkmath.NewInt(1000000)
	d.TxWrappedDelegate(del2.SenderInfo, val2.OperatorAddress, del2BabyDelegatedAmt)

	// Extend the existing del3 delegation
	del3BabyDelegatedAmtAfterJailing := sdkmath.NewInt(500000)
	d.TxWrappedDelegate(del3.SenderInfo, val2.OperatorAddress, del3BabyDelegatedAmtAfterJailing)

	// The first delegation of del3 was slashed. Get the new delegation amount
	del3Delegation, err := stkK.GetDelegation(d.Ctx(), del3.Address(), val2Addr)
	require.NoError(d.t, err)
	del3FirstDelAmtAfterSlashing := val2.TokensFromShares(del3Delegation.Shares).TruncateInt()

	// Totally unbond a delegation
	// Tokens are already slashed, so for total unbonding need to get the new tokens per shares
	del4Delegation, err := stkK.GetDelegation(d.Ctx(), del4.Address(), val2Addr)
	require.NoError(d.t, err)
	del4TotalUnbondAmt := val2.TokensFromShares(del4Delegation.Shares).TruncateInt()
	d.TxWrappedUndelegate(del4.SenderInfo, val2.OperatorAddress, del4TotalUnbondAmt)

	// get updated delegation amount for del5 after slashing
	del5Delegation, err := stkK.GetDelegation(d.Ctx(), del5.Address(), val2Addr)
	require.NoError(d.t, err)
	del5TotalAmtAfterSlashing := val2.TokensFromShares(del5Delegation.Shares).TruncateInt()

	// Partially unbond a delegation with many msgs and re-delegate
	del5BabyUnstakeAmt := sdkmath.NewInt(7)
	d.TxWrappedUndelegate(del5.SenderInfo, val2.OperatorAddress, del5BabyUnstakeAmt)
	d.TxWrappedUndelegate(del5.SenderInfo, val2.OperatorAddress, del5BabyUnstakeAmt)
	d.TxWrappedDelegate(del5.SenderInfo, val2.OperatorAddress, del5BabyUnstakeAmt)

	// new validator should drop active set on same epoch that jailing is processed
	// undelegate here enough tokens to drop active set
	d.TxWrappedUndelegate(val6Oper.SenderInfo, val6Addr.String(), val6SelfDelegatedAmt.Sub(sdkmath.NewInt(5000)))

	d.GenerateNewBlockAssertExecutionSuccess()
	// progress to next epoch to ensure delegation and jailing are processed
	d.ProgressTillFirstBlockTheNextEpoch()
	d.GenerateNewBlockAssertExecutionSuccess()

	// check active set stored in epoching module removed the jailed validator
	// check that jailed validator is still on epoch validator set
	d.AreValsInactive(maxVals, val2Addr, val6Addr)

	// check delegation was created
	del, err := stkK.GetDelegation(d.Ctx(), del2.Address(), val2Addr)
	require.NoError(t, err)
	require.Equal(t, del.DelegatorAddress, del2.Address().String())

	// Check costaker trackers are correct
	// del2 created a delegation at same epoch that the validator got jailed, so the tracker was not even created (skipped due to jailing)
	d.ZeroCostakerRewards(del2.Address())

	// Trackers for val2, del3, del4 y del5 should be zeroed
	d.ZeroCostakerRewards(val2Oper.Address())
	d.ZeroCostakerRewards(del3.Address())
	d.ZeroCostakerRewards(del5.Address())

	// tokens were slashed, it might round up and miss calcs by one micro baby
	d.CheckCostakerRewardsInPointOnePercentMargin(del4.Address(), zeroInt, zeroInt, zeroInt)

	// Trackers for val 1 delegators should be: self delegation unaffected, redelegation slashed amt
	d.CheckCostakerRewards(val1AccAddr, val1SelfDelAmt, zeroInt, zeroInt, currentRwdPeriod)

	// del6 redelegated, so should not have delegation to val2
	// and should have the slashed delegation to val1
	d.CheckCostakerRewardsInPointOnePercentMargin(del6.Address(), del6AmtAfterSlashing, zeroInt, zeroInt)

	// del7 redelegated to val6, which got kicked out of active set, so co-staker tracker should be zeroed
	d.ZeroCostakerRewards(del7.Address())
	// val6 dropped out of active set, so co-staker tracker should be zeroed
	d.ZeroCostakerRewards(val6Oper.Address())

	// =================================================
	// OPERATIONS AFTER VALIDATOR IS JAILED
	// =================================================

	// New delegation to already jailed validator (should continue as zero active baby)
	del3DelegatedAmtAfterJailing := sdkmath.NewInt(100000)
	d.TxWrappedDelegate(del3.SenderInfo, val2.OperatorAddress, del3DelegatedAmtAfterJailing)

	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	d.AreValsInactive(3, val2Addr)

	// check costk tracker is still zero
	d.ZeroCostakerRewards(del3.Address())

	// Unjail the jail validator
	// make sure block time is after the jail timeout
	var valConsPubKey cryptotypes.PubKey
	err = util.Cdc.UnpackAny(val2.ConsensusPubkey, &valConsPubKey)
	require.NoError(d.t, err)
	// check unjailing time
	val2ConsAddr := sdk.ConsAddress(valConsPubKey.Address())
	info, err := slashK.GetValidatorSigningInfo(d.Ctx(), val2ConsAddr)
	require.NoError(d.t, err)
	currBlckTime := d.Ctx().BlockTime()
	timeToUnjail := info.JailedUntil.Sub(currBlckTime)
	require.True(d.t, timeToUnjail > 0)

	// produce blocks till after unjail time
	for currBlckTime.Before(info.JailedUntil.Add(1 * time.Second)) {
		currBlckTime = d.Ctx().BlockTime()
		d.GenerateNewBlockAssertExecutionSuccess()
	}

	d.TxUnjailValidator(val2Oper.SenderInfo, val2.OperatorAddress)
	d.GenerateNewBlockAssertExecutionSuccess()

	// Wait for an epoch
	d.ProgressTillFirstBlockTheNextEpoch()
	// check unjailed validator is back in active set
	d.AreValsInActiveSet(2, val2Addr)

	// Check the active baby is properly set back for delegations to this validator
	// NOTE: Consider that the ones that were slashed will be less than the original staking amount

	// val2 self delegation was slashed
	selfDel, err := stkK.GetDelegation(d.Ctx(), val2Oper.Address(), val2Addr)
	require.NoError(t, err)
	expSelfDelAmt := val2.TokensFromShares(selfDel.Shares).TruncateInt()
	require.True(t, expSelfDelAmt.LT(newValSelfDelegatedAmt), "self delegation should be less than original amount due to slashing", expSelfDelAmt.String())
	// active baby should be less than self delegation amount due to slashing
	d.CheckCostakerRewardsInPointOnePercentMargin(val2Oper.Address(), expSelfDelAmt, zeroInt, zeroInt)

	expectedDel3ActiveBaby := del3FirstDelAmtAfterSlashing.Add(del3BabyDelegatedAmtAfterJailing).Add(del3DelegatedAmtAfterJailing)
	d.CheckCostakerRewardsInPointOnePercentMargin(del3.Address(), expectedDel3ActiveBaby, zeroInt, zeroInt)

	// del4 fully unbonded so tracker should still be zero or one micro, might round up in calcs
	d.CheckCostakerRewardsInPointOnePercentMargin(del4.Address(), zeroInt, zeroInt, zeroInt)

	// del5 got slashed first and then partially unbonded with 2 msgs
	// expected active baby is total delegation after slashing minus the unstake amount
	// There're 2 undelegate msgs of 7 ubbn each, but after the second one, there's a re-delegation for same amount
	expectedDel5ActiveBaby := del5TotalAmtAfterSlashing.Sub(del5BabyUnstakeAmt)
	d.CheckCostakerRewardsInPointOnePercentMargin(del5.Address(), expectedDel5ActiveBaby, zeroInt, zeroInt)
}
func TestCostakingSlashedSteal(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	stkK, costkK := d.App.StakingKeeper, d.App.CostakingKeeper

	// Allow 2 validators in the active set so the new validator (B) can enter.
	d.StakingUpdateParams(2)

	// Validator A: the initial validator
	validators, err := stkK.GetAllValidators(d.Ctx())
	require.NoError(t, err)
	require.Len(t, validators, 1)
	valA := validators[0]
	valAAddr := sdk.MustValAddressFromBech32(valA.OperatorAddress)

	// Delegator with an existing X delegation to validator A
	delegators := d.CreateNStakerAccounts(2)
	delegator := delegators[0]
	selfDelValB := delegators[1]

	delAmtValA := sdkmath.NewInt(20_000000)
	d.TxWrappedDelegate(delegator.SenderInfo, valAAddr.String(), delAmtValA)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch() // executes the delegation at epoch end

	// Sanity: costaking tracks del's A delegation as ActiveBaby = X (score is zero)
	currRwd, err := costkK.GetCurrentRewards(d.Ctx())
	require.NoError(t, err)
	d.CheckCostakerRewards(delegator.Address(), delAmtValA, zeroInt, zeroInt, currRwd.Period)

	// Validator B: create and ensure it is in the active set
	d.TxCreateValidator(selfDelValB.SenderInfo, sdkmath.NewInt(3_000000))
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	valBAddr := sdk.ValAddress(selfDelValB.SenderInfo.Address())
	valB, err := stkK.GetValidator(d.Ctx(), valBAddr)
	require.NoError(t, err)
	require.Equal(t, stktypes.Bonded, valB.Status, "validator B should be bonded")

	valset := d.AreValsInActiveSet(2, valAAddr, valBAddr)

	// Slash validator B.
	// This changes the token/share ratio (costaking marks IsSlashed=true) while keeping B in the active set.
	var valBConsPubKey cryptotypes.PubKey
	err = util.Cdc.UnpackAny(valB.ConsensusPubkey, &valBConsPubKey)
	require.NoError(t, err)
	valBConsAddr := sdk.ConsAddress(valBConsPubKey.Address())

	valBFromValset := FindValInValset(valset, valBAddr)
	valBPower := valBFromValset.Power
	require.True(t, valBPower > 0, "validator B should have positive voting power")

	blkHeightSlashed := d.Ctx().BlockHeader().Height
	_, err = stkK.Slash(d.Ctx(), valBConsAddr, blkHeightSlashed, valBPower, sdkmath.LegacyMustNewDecFromStr("0.16"))
	require.NoError(t, err)

	// Snapshot A delegation tokens (this is what ActiveBaby should equal if B roundtrip is neutral)
	valADel, err := stkK.GetDelegation(d.Ctx(), delegator.Address(), valAAddr)
	require.NoError(t, err)
	valAState, err := stkK.GetValidator(d.Ctx(), valAAddr)
	require.NoError(t, err)
	expActiveBabyFromA := valAState.TokensFromShares(valADel.Shares).TruncateInt()
	require.Equal(t, expActiveBabyFromA.String(), delAmtValA.String(), "expected A delegation tokens to be at least X")

	// Choose Y small so X >= Y and we get the "silent steal" (non-negative) case.
	amtValB := sdkmath.NewInt(1_500000)
	require.True(t, expActiveBabyFromA.GTE(amtValB), "precondition X >= Y should hold")

	// Record the costaker tracker before interacting with B.
	trkBefore, err := costkK.GetCostakerRewards(d.Ctx(), delegator.Address())
	require.NoError(t, err)
	activeBabyBefore := trkBefore.ActiveBaby

	// queue and execute a delegation to the slashed validator B.
	// This creates a real staking delegation at epoch end, but costaking won't add ActiveBaby due to IsSlashed=true.
	d.TxWrappedDelegate(delegator.SenderInfo, valBAddr.String(), amtValB)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// Sanity: delegation to B exists now (created at epoch end above).
	delBDelegation, err := stkK.GetDelegation(d.Ctx(), delegator.Address(), valBAddr)
	require.NoError(t, err)

	// queue and execute a *full* undelegation from B (using current tokens-from-shares),
	// which should remove the delegation and (incorrectly) subtract from the delegator's global ActiveBaby.
	valBState, err := stkK.GetValidator(d.Ctx(), valBAddr)
	require.NoError(t, err)
	unbondAmt := valBState.TokensFromShares(delBDelegation.Shares).TruncateInt()
	require.True(t, unbondAmt.IsPositive(), "expected positive unbond amount for B delegation")

	d.TxWrappedUndelegate(delegator.SenderInfo, valBAddr.String(), unbondAmt)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// Sanity: delegator should not have any delegation to B after undelegation.
	_, err = stkK.GetDelegation(d.Ctx(), delegator.Address(), valBAddr)
	require.Error(t, err)

	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// AFTER FIX: ActiveBaby should equal A-only delegation (no steal from A).
	trk, err := costkK.GetCostakerRewards(d.Ctx(), delegator.Address())
	require.NoError(t, err)
	activeBabyAfter := trk.ActiveBaby

	// Output the before/after values. Use `go test -v` to always show t.Logf output.
	t.Logf("ActiveBaby before B delegate/undelegate: %s", activeBabyBefore.String())
	t.Logf("ActiveBaby after B delegate/undelegate: %s", activeBabyAfter.String())
	t.Logf("Expected ActiveBaby from A delegation: %s", expActiveBabyFromA.String())

	// After the fix: ActiveBaby should be unchanged (equal to A-only delegation)
	// because the post-slash delegation to B was never added to ActiveBaby
	// and therefore shouldn't be subtracted when undelegating
	require.False(t, trk.ActiveBaby.IsNegative(), "ActiveBaby should be non-negative")
	require.True(t, trk.ActiveBaby.Equal(activeBabyBefore),
		"ActiveBaby should be unchanged after delegate/undelegate to slashed validator. got=%s want=%s",
		trk.ActiveBaby.String(), activeBabyBefore.String(),
	)
	d.CheckCostakerRewards(delegator.Address(), delAmtValA, zeroInt, zeroInt, currRwd.Period)
}

func TestCostakingSlashingAndUnbondAll(t *testing.T) {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	stkK, costkK, epochK, slashK := d.App.StakingKeeper, d.App.CostakingKeeper, d.App.EpochingKeeper, d.App.SlashingKeeper

	validators, err := stkK.GetAllValidators(d.Ctx())
	require.NoError(t, err)
	valA := validators[0]
	valAAddr := sdk.MustValAddressFromBech32(valA.OperatorAddress)

	dels := d.CreateNStakerAccounts(2)
	delegator := dels[0]
	delSelfDelegation := dels[1]

	// Delegates to validator A
	delegateAmtValA := sdkmath.NewInt(20_000000)
	d.TxWrappedDelegate(delegator.SenderInfo, valAAddr.String(), delegateAmtValA)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	currRwd, err := costkK.GetCurrentRewards(d.Ctx())
	require.NoError(t, err)
	d.CheckCostakerRewards(delegator.Address(), delegateAmtValA, zeroInt, zeroInt, currRwd.Period)

	// Allow 2 validators in the active set so the new validator (B) can enter.
	d.StakingUpdateParams(2)

	d.TxCreateValidator(delSelfDelegation.SenderInfo, sdkmath.NewInt(10_000000))
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	validators, err = stkK.GetAllValidators(d.Ctx())
	require.NoError(t, err)
	require.Len(t, validators, 2)

	valBAddr := sdk.ValAddress(delSelfDelegation.Address())
	valB := FindValInValidators(validators, valBAddr)
	require.True(t, valB.IsBonded())

	d.AreValsInActiveSet(2, valAAddr, valBAddr)

	// delegates to new val B
	delegateAmtValB := sdkmath.NewInt(3_000000)
	d.TxWrappedDelegate(delegator.SenderInfo, valBAddr.String(), delegateAmtValB)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	amtValAPlusB := delegateAmtValA.Add(delegateAmtValB) // 20 + 3
	d.CheckCostakerRewards(delegator.Address(), amtValAPlusB, zeroInt, zeroInt, currRwd.Period)

	d.JailValidatorForDowntime(valBAddr)

	// B is still in the active set, will be removed at the end of the epoch
	d.AreValsInActiveSet(2, valAAddr, valBAddr)

	delBDelegation, err := stkK.GetDelegation(d.Ctx(), delegator.Address(), valBAddr)
	require.NoError(t, err)

	valBState, err := stkK.GetValidator(d.Ctx(), valBAddr)
	require.NoError(t, err)
	unbondAmt := valBState.TokensFromShares(delBDelegation.Shares).TruncateInt()
	require.True(t, unbondAmt.IsPositive(), "expected positive unbond amount for B delegation")

	// confirm the slashed portion
	slashP, err := slashK.GetParams(d.Ctx())
	require.NoError(t, err)
	decDelegateAmtValB := delegateAmtValB.ToLegacyDec()
	slashedPortion := decDelegateAmtValB.Mul(slashP.SlashFractionDowntime)
	amtValBDel1AfterSlash := decDelegateAmtValB.Sub(slashedPortion).TruncateInt()
	require.Equal(t, unbondAmt.String(), amtValBDel1AfterSlash.String(), "The delegateAmtValB that was delegated prior to jailing slash offence gets slashed")

	t.Logf("slash fraction: %s", slashedPortion.String())
	t.Logf("slash slashP.SlashFractionDowntime: %s", slashP.SlashFractionDowntime.String())

	// After slashing: ActiveBaby = (ValA 20 BABY) + (Val B 3BABY - slashed (3 * 0.01) ≃ 0.03) = 22.97
	// BeforeValidatorSlashed hook reduces ActiveBaby by the slash fraction
	expectedActiveBabyAfterSlash := delegateAmtValA.Add(amtValBDel1AfterSlash)
	d.CheckCostakerRewards(delegator.Address(), expectedActiveBabyAfterSlash, zeroInt, zeroInt, currRwd.Period)

	// Undelegates all from ValB (it will only take effect after epoch ends)
	d.TxWrappedUndelegate(delegator.SenderInfo, valBAddr.String(), unbondAmt)
	d.GenerateNewBlockAssertExecutionSuccess()

	// add and unbonds again before the epoch ends
	delegateAmtValB2 := sdkmath.NewInt(2_000000)
	d.TxWrappedDelegate(delegator.SenderInfo, valBAddr.String(), delegateAmtValB2)
	d.GenerateNewBlockAssertExecutionSuccess()

	d.TxWrappedUndelegate(delegator.SenderInfo, valBAddr.String(), delegateAmtValB2)
	d.GenerateNewBlockAssertExecutionSuccess()
	// reach end of epoch
	d.ProgressTillFirstBlockTheNextEpoch()

	// check that amt staked to healthy ValA is still active
	d.CheckCostakerRewards(delegator.Address(), delegateAmtValA, zeroInt, zeroInt, currRwd.Period)

	// Delegation to B should be removed
	delBDelegation, err = stkK.GetDelegation(d.Ctx(), delegator.Address(), valBAddr)
	require.EqualError(t, err, "no delegation for (address, validator) tuple")

	// Validator B is removed from the active set
	epoch := epochK.GetEpoch(d.Ctx())
	valset := epochK.GetValidatorSet(d.Ctx(), epoch.EpochNumber)
	require.Len(t, valset, 1, "expected only A validator in active set")
	require.True(t, isValidatorInValset(valset, valAAddr), "validator A should be in active set")
	require.False(t, isValidatorInValset(valset, valBAddr), "validator B should not be in active set")

	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// double checks that the delegation of validator A is still healthy
	delADelegation, err := stkK.GetDelegation(d.Ctx(), delegator.Address(), valAAddr)
	require.NoError(t, err)

	valAState, err := stkK.GetValidator(d.Ctx(), valAAddr)
	require.NoError(t, err)
	delegationAAmt := valAState.TokensFromShares(delADelegation.Shares).TruncateInt()
	require.Equal(t, delegationAAmt.String(), delegateAmtValA.String())

	// This check fails and shows the bug where the second full unbond of an slashed baby validator can cause the issue
	d.CheckCostakerRewards(delegator.Address(), delegateAmtValA, zeroInt, zeroInt, currRwd.Period)
}

func TestCostakingSlashingAndUnbondSameEpoch(t *testing.T) {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	stkK, slashK := d.App.StakingKeeper, d.App.SlashingKeeper

	dels := d.CreateNStakerAccounts(2)
	validatorStkAcc := dels[0]
	valAddr := sdk.ValAddress(validatorStkAcc.Address())
	delStkAcc := dels[1]

	// start delegating to the first valid validator
	delegateAmtToActiveVal := sdkmath.NewInt(20_000000)
	d.TxWrappedDelegate(delStkAcc.SenderInfo, d.ValAddress.String(), delegateAmtToActiveVal)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// allows 2 vals
	d.StakingUpdateParams(2)

	// creates validator
	d.TxCreateValidator(validatorStkAcc.SenderInfo, sdkmath.NewInt(10_000000))
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	_, err := stkK.GetValidator(d.Ctx(), valAddr)
	require.NoError(t, err)

	// Delegates to validator slashed
	delegateAmtToSlashVal := sdkmath.NewInt(10_000000)
	d.TxWrappedDelegate(delStkAcc.SenderInfo, valAddr.String(), delegateAmtToSlashVal)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	currExpActiveBaby := delegateAmtToSlashVal.Add(delegateAmtToActiveVal)
	d.CheckCostakerRewards(delStkAcc.Address(), currExpActiveBaby, zeroInt, zeroInt, 1)

	// There is 2 vals and the new added val is in the current epoch valset
	d.AreValsInActiveSet(2, valAddr)
	// jails the validator (slash infraction)
	val := d.JailValidatorForDowntime(valAddr)
	// and continues in the active valset until end of epoch
	d.AreValsInActiveSet(2, valAddr)

	// After slashing, ActiveBaby should be reduced by the slash fraction
	// Get slash params to calculate expected ActiveBaby
	slashP, err := slashK.GetParams(d.Ctx())
	require.NoError(t, err)
	slashedPortion := delegateAmtToSlashVal.ToLegacyDec().Mul(slashP.SlashFractionDowntime)
	delegateAmtToSlashValAfterSlash := delegateAmtToSlashVal.Sub(slashedPortion.TruncateInt())
	expectedActiveBabyAfterSlash := delegateAmtToActiveVal.Add(delegateAmtToSlashValAfterSlash)
	d.CheckCostakerRewards(delStkAcc.Address(), expectedActiveBabyAfterSlash, zeroInt, zeroInt, 1)

	del, err := stkK.GetDelegation(d.Ctx(), delStkAcc.Address(), valAddr)
	require.NoError(t, err)

	fullUbdAmt := val.TokensFromShares(del.Shares).TruncateInt()

	require.Equal(t, fullUbdAmt.String(), delegateAmtToSlashValAfterSlash.String())
	require.True(t, delegateAmtToSlashValAfterSlash.LT(delegateAmtToSlashVal))

	// we are still in the same epoch that the val was jailed and fully unbonding
	d.TxWrappedUndelegate(delStkAcc.SenderInfo, valAddr.String(), fullUbdAmt)
	d.GenerateNewBlockAssertExecutionSuccess()

	// creates a new delegation and unbonds again
	delAmt2 := sdkmath.NewInt(2_000000)
	d.TxWrappedDelegate(delStkAcc.SenderInfo, valAddr.String(), delAmt2)
	d.GenerateNewBlockAssertExecutionSuccess()

	d.TxWrappedUndelegate(delStkAcc.SenderInfo, valAddr.String(), delAmt2)
	d.GenerateNewBlockAssertExecutionSuccess()

	// reach the end of epoch
	d.ProgressTillFirstBlockTheNextEpoch()
	d.GenerateNewBlockAssertExecutionSuccess()
	currExpActiveBaby = delegateAmtToActiveVal

	// after unbonding all from the slashed validator it still has the active amount from healthy validator
	d.CheckCostakerRewards(delStkAcc.Address(), currExpActiveBaby, zeroInt, zeroInt, 1)

	// Should be able to fully unbond from the active and healthy validator
	d.TxWrappedUndelegate(delStkAcc.SenderInfo, d.ValAddress.String(), delegateAmtToActiveVal)
	d.GenerateNewBlockAssertExecutionSuccess()
	d.ProgressTillFirstBlockTheNextEpoch()

	// check that there is no more delegation (even the healthy one was unbonded)
	_, err = stkK.GetDelegation(d.Ctx(), delStkAcc.Address(), d.ValAddress)
	require.EqualError(t, err, "no delegation for (address, validator) tuple")

	// Verify ActiveBaby is zerod out and correctly tracked after all operations
	d.CheckCostakerRewards(delStkAcc.Address(), zeroInt, zeroInt, zeroInt, 1)
}
