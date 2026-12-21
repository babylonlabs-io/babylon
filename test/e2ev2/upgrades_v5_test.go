package e2e2

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/ory/dockertest/v3/docker"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v5/app/params"
	v5 "github.com/babylonlabs-io/babylon/v5/app/upgrades/v5"
	v502 "github.com/babylonlabs-io/babylon/v5/app/upgrades/v5_0_2/testnet"
	"github.com/babylonlabs-io/babylon/v5/crypto/eots"
	"github.com/babylonlabs-io/babylon/v5/test/e2ev2/tmanager"
	"github.com/babylonlabs-io/babylon/v5/testutil/datagen"
	tkeeper "github.com/babylonlabs-io/babylon/v5/testutil/keeper"
	bbn "github.com/babylonlabs-io/babylon/v5/types"
	btclctypes "github.com/babylonlabs-io/babylon/v5/x/btclightclient/types"
	bstypes "github.com/babylonlabs-io/babylon/v5/x/btcstaking/types"
	ftypes "github.com/babylonlabs-io/babylon/v5/x/finality/types"
	ictvtypes "github.com/babylonlabs-io/babylon/v5/x/incentive/types"
	minttypes "github.com/babylonlabs-io/babylon/v5/x/mint/types"
)

// TestBTCStakingSunsetTestnetUpgrades follows Genesis testnet: v4.8.0 with live
// BTC staking -> v5 on released v5.0.1 -> more than one epoch -> v5.0.2.
// Both upgrades use governance plans and preserve every node's data directory.
// It verifies the sunset before the event repair, then future lifecycle events:
//
//   - the handler only sets parameters: incentive and costaking fee portions
//     are zero, max_active_finality_providers is zero
//   - the finality EndBlocker never runs again: the last block finalized before
//     the upgrade stays the last one, the blocks rewarding had not reached keep
//     their gauges, FP rewards freeze, and no cache is written from H on
//   - MsgCreateBTCDelegation and MsgCreateFinalityProvider have no route in the
//     new binary and are rejected at CheckTx, finality votes are rejected
//     because blocks are no longer indexed
//   - BABY staking, epochs and block production continue
//   - inflation drops from 5.5% to 2%, the share that always went to BABY stakers
//   - the routes that stay keep working: covenant signatures and an inclusion
//     proof activate a delegation pending at H, an active delegation unbonds on
//     Bitcoin and reports it; BTC staking, co-staking and FP rewards earned
//     before the upgrade are withdrawn
//   - after v5.0.2, a fresh FP status change and a delegation expiry emit their
//     lifecycle events exactly once without halting or restoring voting power
func TestBTCStakingSunsetTestnetUpgrades(t *testing.T) {
	// not parallel: two voting FPs and three delegations make this the heaviest
	// chain in the package, and the full node it queries falls behind when it
	// shares the runner with every other e2e chain
	tm := tmanager.NewTmWithUpgrade(t, 0, "v4.8.0-testnet")
	chainVal := tm.ChainValidator()
	n := tm.Chains[tmanager.CHAIN_ID_BABYLON].Nodes[0]

	tm.Start()
	chainVal.WaitUntilBlkHeight(3)
	setBTCStakingTimingParams(t, n, chainVal)

	// =====================================================================
	// Wallets
	// =====================================================================
	wFp1 := n.CreateWallet("fp1")
	wFp2 := n.CreateWallet("fp2")
	del1 := n.CreateWallet("del1")
	del2 := n.CreateWallet("del2")
	del3 := n.CreateWallet("del3")
	del4 := n.CreateWallet("del4") // its delegation is still pending at H
	late := n.CreateWallet("late") // tries to join after the sunset
	wallets := []*tmanager.WalletSender{wFp1, wFp2, del1, del2, del3, del4, late}

	initAmt := sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(100_000000))
	keyNames := make([]string, 0, len(wallets))
	for _, w := range wallets {
		w.VerifySentTx = true
		n.SendCoins(w.Address.String(), sdk.NewCoins(initAmt))
		n.WaitForNextBlock()
		keyNames = append(keyNames, w.KeyName)
	}
	n.UpdateWalletAccSeqNumber(keyNames...)

	// =====================================================================
	// Live BTC staking on the released binary
	// =====================================================================
	fp1 := n.NewFpWithWallet(wFp1)
	fp1.CommitPubRand()
	fp2 := n.NewFpWithWallet(wFp2)
	fp2.CommitPubRand()
	fp1PK := fp1.PublicKey.MustToBTCPK()
	del1Resp, del1SK := n.CreateBtcDelegation(del1, fp1PK) // unbonds after the upgrade
	n.CreateBtcDelegation(del2, fp1PK)
	// del3 uses the short pre-upgrade test parameter value. It is active before
	// H and naturally expires after H when the simulated BTC chain advances.
	del3SK, _, err := datagen.GenRandomBTCKeyPair(n.Tm.R)
	require.NoError(t, err)
	del3Msg, del3Info := n.BuildSingleSigDelegationMsg(
		del3, del3SK, fp2.PublicKey.MustToBTCPK(), int64(2*10e8),
		uint16(n.QueryBtcStakingParams().MinStakingTimeBlocks),
	)
	n.CreateBTCDelegation(del3.KeyName, del3Msg)
	n.WaitForNextBlock()
	del3Resp := n.ActivateBtcDelegation(del3, del3Info.StakingTx.TxHash().String())
	del3Hash := del3Info.StakingTx.TxHash().String()
	del3ExpiryHeight := del3Resp.EndHeight - del3Resp.UnbondingTime
	del1StakingTx, _, err := bbn.NewBTCTxFromHex(del1Resp.StakingTxHex)
	require.NoError(t, err)
	del1Hash := del1StakingTx.TxHash().String()
	// registered without a covenant signature, so it is still pending at H
	pendingSK, _, err := datagen.GenRandomBTCKeyPair(n.Tm.R)
	require.NoError(t, err)
	pendingMsg, pendingInfo := n.BuildSingleSigDelegationMsg(del4, pendingSK, fp1PK, int64(2*10e8), 1000)
	n.CreateBTCDelegation(del4.KeyName, pendingMsg)
	pendingHash := pendingInfo.StakingTx.TxHash().String()

	n.WaitUntilCurrentEpochIsSealedAndFinalized(1)
	activatedHeight := n.WaitFinalityIsActivated()
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_ACTIVE), 3)
	require.Equal(t, "PENDING", n.QueryBTCDelegation(pendingHash).StatusDesc)
	// del2 also stakes BABY, so it earns co-staking rewards until the sunset
	n.WrappedDelegate(del2.KeyName, chainVal.Wallet.ValidatorAddress, sdkmath.NewInt(10_000000))
	n.WaitForEpochEnd()

	fps := []*tmanager.FinalityProvider{fp1, fp2}
	fpAddrs := []string{fp1.Addr(), fp2.Addr()}
	sigTimeout := uint64(queryFinalityParams(t, n).FinalitySigTimeout)

	voteAllUntilCurrent(fps)
	n.WaitForNextBlocks(sigTimeout + 1)
	voteAllUntilCurrent(fps)
	n.WaitForNextBlocks(sigTimeout + 1)

	finalizedBefore := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED)
	require.GreaterOrEqual(t, finalizedBefore, activatedHeight)
	require.Len(t, queryActiveFpsAtHeight(t, n, latestHeight(t, n)), 2)
	rewardsBefore := n.QueryFinalityProviderRewards(fpAddrs)
	for _, addr := range fpAddrs {
		require.True(t, rewardsBefore[addr].IsAllPositive(), "fp %s has no rewards before upgrade", addr)
	}
	costkRewardsBefore := n.QueryIctvRewardGauges([]string{del2.Address.String()}, ictvtypes.COSTAKER)[del2.Address.String()]
	require.True(t, costkRewardsBefore.IsAllPositive(), "del2 has no co-staking rewards before upgrade")
	ictvBefore := queryIncentiveParams(t, n)
	costkBefore := n.QueryCostkParams()
	require.True(t, ictvBefore.BtcStakingPortion.IsPositive())
	require.True(t, costkBefore.CostakingPortion.IsPositive())
	inflationBefore, provisionsBefore := queryMint(t, n)
	require.Equal(t, "0.055000000000000000", inflationBefore.String())
	mintedPerSecBefore := mintedPerSecond(t, n, latestHeight(t, n)-1)
	t.Logf("before upgrade: inflation %s, annual provisions %s, minted %.0f ubbn/s", inflationBefore, provisionsBefore, mintedPerSecBefore)
	tipBeforeUpgrade, err := n.QueryTip()
	require.NoError(t, err)
	require.Less(t, tipBeforeUpgrade.Height, del3ExpiryHeight, "del3 must remain active through the upgrade")
	require.Equal(t, "ACTIVE", n.QueryBTCDelegation(del3Hash).StatusDesc)
	t.Logf("before upgrade: activated %d, last finalized %d, fp rewards %v", activatedHeight, finalizedBefore, rewardsBefore)

	// =====================================================================
	// The sunset upgrade. FPs keep voting until the old binary halts, so the
	// last blocks before it are finalized but, with the reward lag, never paid.
	// =====================================================================
	const v5Tag = "v5.0.1-testnet"
	if !tmanager.ImageExistsLocally(tmanager.BabylonContainerNameBeforeUpgrade + ":" + v5Tag) {
		require.NoError(t, tm.Pool.Client.PullImage(docker.PullImageOptions{Repository: tmanager.BabylonContainerNameBeforeUpgrade, Tag: v5Tag}, docker.AuthConfiguration{}))
	}
	upgradeHeight := latestHeight(t, n) + 25
	govMsg, preUpgrade := createGovPropAndPreUpgradeFunc(t, chainVal.Wallet.WalletSender, v5.UpgradeName, int64(upgradeHeight))
	voting := keepVotingUntil(fps, upgradeHeight-1)
	tm.Upgrade(govMsg, preUpgrade, tmanager.BabylonContainerNameBeforeUpgrade, v5Tag)
	<-voting
	// signing bumps the local sequence even when the halted node dropped the tx
	n.UpdateWalletAccSeqNumber(keyNames...)

	appliedAt := uint64(n.QueryAppliedPlan(v5.UpgradeName))
	require.Equal(t, upgradeHeight, appliedAt)

	// Run the released sunset binary for more than an epoch before the repair.
	// Keep the same transaction node so its wallets survive both restarts.
	epochAfterV5 := n.QueryCurrentEpoch().CurrentEpoch
	n.WaitForNextBlocks(n.ChainConfig.EpochLength + 1)
	require.Greater(t, n.QueryCurrentEpoch().CurrentEpoch, epochAfterV5)
	require.Greater(t, latestHeight(t, n)-appliedAt, n.ChainConfig.EpochLength)

	// =====================================================================
	// What the handler left behind
	// =====================================================================
	// 1. params: no reward portion anywhere, no active finality provider
	ictvAfter := queryIncentiveParams(t, n)
	require.True(t, ictvAfter.BtcStakingPortion.IsZero())
	require.True(t, ictvAfter.FpPortion.IsZero())
	costkAfter := n.QueryCostkParams()
	require.True(t, costkAfter.CostakingPortion.IsZero())
	require.True(t, costkAfter.ValidatorsPortion.IsZero())
	require.True(t, costkBefore.ScoreRatioBtcByBaby.Equal(costkAfter.ScoreRatioBtcByBaby), "unrelated costaking params must be untouched")
	require.Zero(t, queryFinalityParams(t, n).MaxActiveFinalityProviders)

	// 2. the chain keeps producing and the finality EndBlocker never ran again
	n.WaitForNextBlocks(sigTimeout + 2)
	tip := latestHeight(t, n)

	// inflation: the new binary mints 2% of supply instead of 5.5%, and the
	// minter was re-based on the supply at the upgrade block
	inflationAfter, provisionsAfter := queryMint(t, n)
	require.Equal(t, minttypes.InitialInflationRateAsDec(), inflationAfter)
	require.Equal(t, "0.020000000000000000", inflationAfter.String())
	require.True(t, provisionsAfter.LT(provisionsBefore))
	require.InEpsilon(t, inflationAfter.MulInt(queryTotalSupply(t, n)).MustFloat64(), provisionsAfter.MustFloat64(), 0.001)
	mintedPerSecAfter := mintedPerSecond(t, n, tip-1)
	require.InEpsilon(t, 0.02/0.055, mintedPerSecAfter/mintedPerSecBefore, 0.05, "minting should drop to 2/5.5 of the pre-upgrade rate")
	t.Logf("after upgrade: inflation %s, annual provisions %s, minted %.0f ubbn/s (%.1f%% of before)",
		inflationAfter, provisionsAfter, mintedPerSecAfter, 100*mintedPerSecAfter/mintedPerSecBefore)
	lastIndexed := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_ANY)
	lastFinalized := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED)
	require.Equal(t, appliedAt-1, lastIndexed, "the old binary indexed H-1 in its last EndBlock, the new one indexes nothing")
	require.GreaterOrEqual(t, lastFinalized, finalizedBefore)
	require.LessOrEqual(t, lastFinalized, appliedAt-2, "H-1 never finalizes: its votes arrive in block H, when the EndBlocker no longer runs")
	require.Empty(t, queryActiveFpsAtHeight(t, n, tip))
	require.NoError(t, queryVotingPowerDist(n, appliedAt-1), "the old binary wrote the last cache at H-1")
	require.Error(t, queryVotingPowerDist(n, appliedAt), "the upgrade block writes no cache")
	require.Error(t, queryVotingPowerDist(n, tip), "no cache may be written after the upgrade")
	t.Logf("upgrade applied at %d: last indexed %d, last finalized %d, tip %d", appliedAt, lastIndexed, lastFinalized, tip)

	// 3. the handler pays nothing: rewarding ran for the last time at H-1 with
	//    its usual lag, so the last paid block is at most H-1-timeout and every
	//    block above it keeps its gauge for good; post-upgrade gauges are empty
	//    because the portion is zero
	lastPaid := appliedAt - 1
	for ; lastPaid > finalizedBefore; lastPaid-- {
		if _, err := queryBTCStakingGauge(n, lastPaid); err != nil {
			break
		}
	}
	require.Greater(t, lastPaid, finalizedBefore, "some block before the halt must have been paid")
	require.LessOrEqual(t, lastPaid, appliedAt-1-sigTimeout, "rewarding lags by finality_sig_timeout and never catches up after the upgrade")
	for h := lastPaid + 1; h < appliedAt; h++ {
		coins, err := queryBTCStakingGauge(n, h)
		require.NoError(t, err, "block %d keeps its gauge: nothing pays it after the upgrade", h)
		require.True(t, coins.IsAllPositive(), "block %d should hold its unpaid rewards, got %v", h, coins)
	}
	t.Logf("last paid block %d, %d blocks keep unpaid gauges", lastPaid, appliedAt-1-lastPaid)
	postCoins, err := queryBTCStakingGauge(n, tip-1)
	require.True(t, err != nil || postCoins.IsZero(), "post-upgrade gauge at %d should be empty, got %v", tip-1, postCoins)

	// 4. FP rewards, paid up to H-1 by the old binary, never move again
	rewardsAfter := n.QueryFinalityProviderRewards(fpAddrs)
	for _, addr := range fpAddrs {
		require.True(t, rewardsAfter[addr].IsAllGTE(rewardsBefore[addr]), "fp %s lost rewards across the upgrade", addr)
	}
	n.WaitForNextBlocks(sigTimeout + 1)
	require.Equal(t, rewardsAfter, n.QueryFinalityProviderRewards(fpAddrs), "fp rewards must be frozen after the upgrade")
	t.Logf("fp rewards after upgrade %v", rewardsAfter)

	// 5. new BTC stake and new finality providers have no route in the new
	//    binary; a finality vote is rejected because nothing is indexed
	fpSK, _, err := datagen.GenRandomBTCKeyPair(n.Tm.R)
	require.NoError(t, err)
	newFp, err := datagen.GenCustomFinalityProvider(n.Tm.R, fpSK, late.Address)
	require.NoError(t, err)
	code, rawLog := submitExpectingFailure(t, late, &bstypes.MsgCreateFinalityProvider{
		Addr:        late.Address.String(),
		BtcPk:       newFp.BtcPk,
		Pop:         newFp.Pop,
		Commission:  bstypes.NewCommissionRates(*newFp.Commission, newFp.CommissionInfo.MaxRate, newFp.CommissionInfo.MaxChangeRate),
		Description: newFp.Description,
	})
	require.Contains(t, rawLog, "no message handler found", "MsgCreateFinalityProvider must have no route")
	t.Logf("MsgCreateFinalityProvider rejected with code %d: %s", code, rawLog)

	stakerSK, _, err := datagen.GenRandomBTCKeyPair(n.Tm.R)
	require.NoError(t, err)
	delMsg, _ := n.BuildSingleSigDelegationMsg(late, stakerSK, fp1.PublicKey.MustToBTCPK(), int64(2*10e8), 1000)
	code, rawLog = submitExpectingFailure(t, late, delMsg)
	require.Contains(t, rawLog, "no message handler found", "MsgCreateBTCDelegation must have no route")
	t.Logf("MsgCreateBTCDelegation rejected with code %d: %s", code, rawLog)

	code, rawLog = submitVoteAt(fp2, tip)
	require.NotZero(t, code)
	require.Contains(t, rawLog, "Block is not found", "votes must fail because nothing is indexed after the upgrade")
	t.Logf("MsgAddFinalitySig for %d rejected with code %d: %s", tip, code, rawLog)

	// 6. BABY staking and epochs continue, nobody got jailed, history intact
	n.WrappedDelegate(late.KeyName, chainVal.Wallet.ValidatorAddress, sdkmath.NewInt(1_000000))
	epochBefore := n.QueryCurrentEpoch().CurrentEpoch
	n.WaitForEpochEnd()
	require.Greater(t, n.QueryCurrentEpoch().CurrentEpoch, epochBefore)
	require.Equal(t, activatedHeight, n.QueryActivatedHeight())
	for _, fp := range fps {
		require.False(t, n.QueryFinalityProvider(fp.PublicKey.MarshalHex()).Jailed)
	}
	require.Equal(t, lastIndexed, queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_ANY))
	require.Equal(t, lastFinalized, queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED))

	// 7. the routes that stay let pending stake complete and existing stake
	//    leave: the covenant quorum and the inclusion proof activate the
	//    delegation pending at H, an active delegation unbonds on Bitcoin and
	//    reports it, and the BTC staking, co-staking and FP rewards earned
	//    before the upgrade are withdrawn
	require.Equal(t, "PENDING", n.QueryBTCDelegation(pendingHash).StatusDesc)
	n.ActivateBtcDelegation(del4, pendingHash)
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_ACTIVE), 4)
	n.UndelegateBtc(del1, del1SK, del1Hash)
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_ACTIVE), 3)
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_UNBONDED), 1)

	denom := appparams.DefaultBondDenom
	for _, c := range []struct {
		wallet *tmanager.WalletSender
		holder ictvtypes.StakeholderType
		// a BTC staker's withdrawal also pays its co-staking rewards
		paid []ictvtypes.StakeholderType
	}{
		{del1, ictvtypes.BTC_STAKER, []ictvtypes.StakeholderType{ictvtypes.BTC_STAKER}},
		{del2, ictvtypes.BTC_STAKER, []ictvtypes.StakeholderType{ictvtypes.BTC_STAKER, ictvtypes.COSTAKER}},
		{wFp1, ictvtypes.FINALITY_PROVIDER, []ictvtypes.StakeholderType{ictvtypes.FINALITY_PROVIDER}},
	} {
		addr := c.wallet.Address.String()
		expected := sdk.NewCoins()
		for _, holder := range c.paid {
			rewards := n.QueryIctvRewardGauges([]string{addr}, holder)[addr]
			require.True(t, rewards.IsAllPositive(), "%s %s has nothing to withdraw", holder, addr)
			expected = expected.Add(rewards...)
		}
		before := n.QueryAllBalances(addr).AmountOf(denom)
		fee := n.WithdrawReward(c.wallet, c.holder)
		after := n.QueryAllBalances(addr).AmountOf(denom)
		require.Equal(t, before.Add(expected.AmountOf(denom)).Sub(fee.AmountOf(denom)), after, "%s %s should receive %v minus the fee", c.holder, addr, expected)
		t.Logf("%s %s withdrew %v", c.holder, addr, expected)
	}

	// 8. Apply the event repair to a chain that already executed v5. The last
	// pre-v5 cache still exists, but the previous block has no cache.
	require.NoError(t, queryVotingPowerDist(n, appliedAt-1))
	require.Error(t, queryVotingPowerDist(n, latestHeight(t, n)-1))
	repairHeight := latestHeight(t, n) + 25
	govMsg, preUpgrade = createGovPropAndPreUpgradeFunc(t, chainVal.Wallet.WalletSender, v502.UpgradeName, int64(repairHeight))
	tm.Upgrade(govMsg, preUpgrade, tmanager.BabylonContainerName, "latest")
	require.Equal(t, repairHeight, uint64(n.QueryAppliedPlan(v502.UpgradeName)))
	require.Equal(t, appliedAt, uint64(n.QueryAppliedPlan(v5.UpgradeName)), "the repair must not rerun v5")
	n.UpdateWalletAccSeqNumber(keyNames...)
	n.WaitForNextBlocks(n.ChainConfig.EpochLength + 1)
	require.Greater(t, latestHeight(t, n)-repairHeight, n.ChainConfig.EpochLength)

	// Submit a fresh status transition with a test-owned key. This tests event
	// delivery, not recovery of INACTIVE events already lost during v5.
	// Slash fp1, not fp2: del3 must expire under an unslashed FP to expose a
	// subtraction from zero if the repair reconstructs an empty power cache.
	statusEventStartHeight := latestHeight(t, n) + 1
	late.SubmitMsgs(&bstypes.MsgSelectiveSlashingEvidence{
		Signer: late.Addr(), RecoveredFpBtcSk: fp1.BtcPrivKey.Serialize(),
	})
	n.WaitForNextBlocks(2)
	requireBlocksHaveFinalityProviderStatusEvent(t, n, statusEventStartHeight, latestHeight(t, n), fp1.PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_SLASHED)

	// 9. Expire an existing delegation well after both upgrades. No activation
	// occurs in this block to offset the negative stake delta.
	require.Equal(t, "ACTIVE", n.QueryBTCDelegation(del3Hash).StatusDesc)
	tipBeforeExpiry, err := n.QueryTip()
	require.NoError(t, err)
	require.Less(t, tipBeforeExpiry.Height, del3ExpiryHeight, "del3 must remain active until the test advances BTC")
	expiryEventStartHeight := latestHeight(t, n) + 1
	advanceBTCTipTo(t, n, late, del3ExpiryHeight)
	expiryEventEndHeight := latestHeight(t, n)
	requireBlocksHaveExpiredDelegationEvent(t, n, expiryEventStartHeight, expiryEventEndHeight, del3Hash)
	expired := n.QueryBTCDelegation(del3Hash)
	require.Equal(t, "EXPIRED", expired.StatusDesc)
	require.Nil(t, expired.UndelegationResponse.DelegatorUnbondingInfoResponse, "natural expiry must not create an undelegation record")
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_ACTIVE), 2)
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_EXPIRED), 1)
	tip = latestHeight(t, n)
	require.Zero(t, queryFinalityParams(t, n).MaxActiveFinalityProviders)
	require.Empty(t, queryActiveFpsAtHeight(t, n, tip), "natural expiry must not restore voting power")

	// Advancing through the actual staking-output timelock changes nothing on
	// Babylon: the staker spends that output directly on Bitcoin if desired.
	advanceBTCTipTo(t, n, late, del3Resp.EndHeight)
	require.Equal(t, "EXPIRED", n.QueryBTCDelegation(del3Hash).StatusDesc)
	tip = latestHeight(t, n)
	require.Empty(t, queryActiveFpsAtHeight(t, n, tip))
	t.Logf("del3 expired at BTC height %d; staking-output timelock ended at %d", del3ExpiryHeight, del3Resp.EndHeight)

	// Events do not repeat across later blocks, and finality stays off. Check
	// each node's local events; those are not established by app-hash equality.
	for _, node := range tm.Chains[tmanager.CHAIN_ID_BABYLON].AllNodes() {
		require.Eventually(t, func() bool {
			height, err := node.LatestBlockNumber()
			return err == nil && height > tip+3
		}, 2*time.Minute, time.Second, "node %s halted after the repair", node.Name)
		height := latestHeight(t, node)
		requireBlocksHaveExpiredDelegationEvent(t, node, repairHeight, height, del3Hash)
		requireBlocksHaveFinalityProviderStatusEvent(t, node, repairHeight, height, fp1.PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_SLASHED)
		require.Empty(t, queryActiveFpsAtHeight(t, node, height))
		require.Equal(t, lastIndexed, queryLastBlockHeight(t, node, ftypes.QueriedBlockStatus_ANY))
		require.Equal(t, lastFinalized, queryLastBlockHeight(t, node, ftypes.QueriedBlockStatus_FINALIZED))
	}
}

// keepVotingUntil votes for every new height, one behind the tip, until the
// chain reaches stopHeight or stops answering. It never calls require, so it
// is safe to run while the test goroutine blocks inside tm.Upgrade.
func keepVotingUntil(fps []*tmanager.FinalityProvider, stopHeight uint64) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		rpc := fps[0].Node.RpcClient
		for {
			status, err := rpc.Status(context.Background())
			if err != nil {
				return
			}
			tip := uint64(status.SyncInfo.LatestBlockHeight)
			for _, fp := range fps {
				for fp.LastBlockHeightVoted+1 < tip {
					if !tryVote(fp, fp.LastBlockHeightVoted+1) {
						return
					}
				}
			}
			if tip >= stopHeight {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	return done
}

// tryVote is FinalityProvider.AddFinalityVote without assertions: it returns
// false as soon as the node stops accepting transactions.
func tryVote(fp *tmanager.FinalityProvider, height uint64) bool {
	h := int64(height)
	block, err := fp.Node.RpcClient.Block(context.Background(), &h)
	if err != nil {
		return false
	}
	appHash := block.Block.AppHash
	idx := height - fp.CommitStartHeight

	sig, err := eots.Sign(fp.BtcPrivKey, fp.PubRandList.SRList[idx], append(sdk.Uint64ToBigEndian(height), appHash...))
	if err != nil {
		return false
	}
	msg := &ftypes.MsgAddFinalitySig{
		Signer:       fp.Addr(),
		FpBtcPk:      fp.PublicKey,
		BlockHeight:  height,
		PubRand:      &fp.PubRandList.PRList[idx],
		Proof:        fp.PubRandList.ProofList[idx].ToProto(),
		BlockAppHash: appHash,
		FinalitySig:  bbn.NewSchnorrEOTSSigFromModNScalar(sig),
	}
	if _, err := fp.Node.SubmitTx(fp.SignMsg(msg)); err != nil {
		return false
	}
	fp.LastBlockHeightVoted = height
	fp.PubRandListIdx = idx + 1
	return true
}

func requireBlocksHaveExpiredDelegationEvent(t *testing.T, n *tmanager.Node, firstHeight, lastHeight uint64, stakingTxHash string) {
	t.Helper()
	matches := 0
	for height := firstHeight; height <= lastHeight; height++ {
		for _, event := range blockEvents(t, n, height) {
			if event.Type != "babylon.btcstaking.v1.EventBTCDelegationExpired" {
				continue
			}
			if eventAttribute(event, "staking_tx_hash") == stakingTxHash && eventAttribute(event, "new_state") == bstypes.BTCDelegationStatus_EXPIRED.String() {
				matches++
			}
		}
	}
	require.Equal(t, 1, matches, "blocks %d-%d must emit exactly one EventBTCDelegationExpired for %s", firstHeight, lastHeight, stakingTxHash)
}

func requireBlocksHaveFinalityProviderStatusEvent(t *testing.T, n *tmanager.Node, firstHeight, lastHeight uint64, fpPk string, status bstypes.FinalityProviderStatus) {
	t.Helper()
	matches := 0
	for height := firstHeight; height <= lastHeight; height++ {
		for _, event := range blockEvents(t, n, height) {
			if event.Type == "babylon.btcstaking.v1.EventFinalityProviderStatusChange" &&
				eventAttribute(event, "btc_pk") == fpPk && eventAttribute(event, "new_state") == status.String() {
				matches++
			}
		}
	}
	require.Equal(t, 1, matches, "blocks %d-%d must emit exactly one %s status event for %s", firstHeight, lastHeight, status, fpPk)
}

func eventAttribute(event abci.Event, key string) string {
	for _, attribute := range event.Attributes {
		if attribute.Key == key {
			return strings.Trim(attribute.Value, "\"")
		}
	}
	return ""
}

func blockEvents(t *testing.T, n *tmanager.Node, height uint64) []abci.Event {
	h := int64(height)
	results, err := n.RpcClient.BlockResults(context.Background(), &h)
	require.NoError(t, err)
	return results.FinalizeBlockEvents
}

// queryMint goes through abci_query and the gogoproto unmarshal because the
// grpc codec cannot decode the mint module's bytes-typed LegacyDec fields.
func queryMint(t *testing.T, n *tmanager.Node) (inflation, annualProvisions sdkmath.LegacyDec) {
	abciQuery := func(path string, resp interface{ Unmarshal([]byte) error }) {
		res, err := n.RpcClient.ABCIQuery(context.Background(), path, nil)
		require.NoError(t, err)
		require.Zero(t, res.Response.Code, "%s: %s", path, res.Response.Log)
		require.NoError(t, resp.Unmarshal(res.Response.Value))
	}
	var ir minttypes.QueryInflationRateResponse
	abciQuery("/babylon.mint.v1.Query/InflationRate", &ir)
	var ap minttypes.QueryAnnualProvisionsResponse
	abciQuery("/babylon.mint.v1.Query/AnnualProvisions", &ap)
	return ir.InflationRate, ap.AnnualProvisions
}

func queryTotalSupply(t *testing.T, n *tmanager.Node) sdkmath.Int {
	var supply sdkmath.Int
	n.BankQuery(func(qc banktypes.QueryClient) {
		resp, err := qc.SupplyOf(context.Background(), &banktypes.QuerySupplyOfRequest{Denom: appparams.DefaultBondDenom})
		require.NoError(t, err)
		supply = resp.Amount.Amount
	})
	return supply
}

// mintedPerSecond returns the ubbn minted in block height divided by the
// block interval, which is what the time-based minter keeps constant
func mintedPerSecond(t *testing.T, n *tmanager.Node, height uint64) float64 {
	h := int64(height)
	results, err := n.RpcClient.BlockResults(context.Background(), &h)
	require.NoError(t, err)
	minted := 0.0
	for _, ev := range results.FinalizeBlockEvents {
		if ev.Type != minttypes.EventTypeMint {
			continue
		}
		for _, attr := range ev.Attributes {
			if attr.Key == sdk.AttributeKeyAmount {
				minted, err = strconv.ParseFloat(attr.Value, 64)
				require.NoError(t, err)
			}
		}
	}
	require.Positive(t, minted, "block %d minted nothing", height)
	cur, err := n.RpcClient.Block(context.Background(), &h)
	require.NoError(t, err)
	prevH := h - 1
	prev, err := n.RpcClient.Block(context.Background(), &prevH)
	require.NoError(t, err)
	return minted / cur.Block.Time.Sub(prev.Block.Time).Seconds()
}

func queryIncentiveParams(t *testing.T, n *tmanager.Node) ictvtypes.Params {
	var resp *ictvtypes.QueryParamsResponse
	n.IncentiveQuery(func(qc ictvtypes.QueryClient) {
		var err error
		resp, err = qc.Params(context.Background(), &ictvtypes.QueryParamsRequest{})
		require.NoError(t, err)
	})
	return resp.Params
}

func queryVotingPowerDist(n *tmanager.Node, height uint64) error {
	var err error
	n.FinalityQuery(func(qc ftypes.QueryClient) {
		_, err = qc.VotingPowerDistribution(context.Background(), &ftypes.QueryVotingPowerDistributionRequest{Height: height})
	})
	return err
}

// submitExpectingFailure broadcasts msg from w and returns the code and log of
// the rejection. A message without a route is rejected at CheckTx, so the
// broadcast itself fails; a message that passes CheckTx must then fail on
// execution.
func submitExpectingFailure(t *testing.T, w *tmanager.WalletSender, msg sdk.Msg) (uint32, string) {
	hash, err := w.Node.SubmitTx(w.SignMsg(msg))
	if err != nil {
		// the signature bumped the local sequence for a tx the chain never saw
		w.Node.UpdateWalletAccSeqNumber(w.KeyName)
		return 1, err.Error()
	}
	w.Node.WaitForNextBlock()
	resp := w.Node.QueryTxByHash(hash)
	require.NotZero(t, resp.TxResponse.Code, "%T should have been rejected", msg)
	return resp.TxResponse.Code, resp.TxResponse.RawLog
}

func voteAllUntilCurrent(fps []*tmanager.FinalityProvider) {
	for _, fp := range fps {
		fp.AddFinalityVoteUntilCurrentHeight()
	}
}

// submitVoteAt votes for exactly one height and returns the tx result code and log
func submitVoteAt(fp *tmanager.FinalityProvider, height uint64) (uint32, string) {
	fp.LastBlockHeightVoted = height - 1
	fp.PubRandListIdx = height - fp.CommitStartHeight
	verify := fp.VerifySentTx
	fp.VerifySentTx = false
	fp.AddFinalityVote()
	fp.VerifySentTx = verify

	fp.Node.WaitForNextBlock()
	resp := fp.Node.QueryTxByHash(fp.Txs[len(fp.Txs)-1])
	return resp.TxResponse.Code, resp.TxResponse.RawLog
}

func latestHeight(t *testing.T, n *tmanager.Node) uint64 {
	h, err := n.LatestBlockNumber()
	require.NoError(t, err)
	return h
}

func queryFinalityParams(t *testing.T, n *tmanager.Node) ftypes.Params {
	var resp *ftypes.QueryParamsResponse
	n.FinalityQuery(func(qc ftypes.QueryClient) {
		var err error
		resp, err = qc.Params(context.Background(), &ftypes.QueryParamsRequest{})
		require.NoError(t, err)
	})
	return resp.Params
}
func queryLastBlockHeight(t *testing.T, n *tmanager.Node, status ftypes.QueriedBlockStatus) uint64 {
	var resp *ftypes.QueryListBlocksResponse
	n.FinalityQuery(func(qc ftypes.QueryClient) {
		var err error
		resp, err = qc.ListBlocks(context.Background(), &ftypes.QueryListBlocksRequest{
			Status:     status,
			Pagination: &query.PageRequest{Limit: 1, Reverse: true},
		})
		require.NoError(t, err)
	})
	if len(resp.Blocks) == 0 {
		return 0
	}
	return resp.Blocks[0].Height
}
func queryActiveFpsAtHeight(t *testing.T, n *tmanager.Node, height uint64) []*ftypes.ActiveFinalityProvidersAtHeightResponse {
	var resp *ftypes.QueryActiveFinalityProvidersAtHeightResponse
	n.FinalityQuery(func(qc ftypes.QueryClient) {
		var err error
		resp, err = qc.ActiveFinalityProvidersAtHeight(context.Background(), &ftypes.QueryActiveFinalityProvidersAtHeightRequest{Height: height})
		require.NoError(t, err)
	})
	return resp.FinalityProviders
}

// advanceBTCTipTo inserts simulated BTC headers and requires block production
// after finality processes the last batch's BTC tip in the next BeginBlock.
func advanceBTCTipTo(t *testing.T, n *tmanager.Node, reporter *tmanager.WalletSender, target uint32) {
	t.Helper()
	const (
		maxHeadersPerTx = 5
		headerGasLimit  = 5_000_000
	)

	tipResp, err := n.QueryTip()
	require.NoError(t, err)
	if tipResp.Height >= target {
		return
	}

	tip, err := tkeeper.ParseBTCHeaderInfoResponseToInfo(tipResp)
	require.NoError(t, err)
	blocks := datagen.GenNEmptyBlocks(n.Tm.R, uint64(target-tipResp.Height), tip.Header.ToBlockHeader())
	headers := make([]bbn.BTCHeaderBytes, len(blocks))
	for i, block := range blocks {
		headers[i] = bbn.NewBTCHeaderBytesFromBlockHeader(&block.Block.Header)
	}

	var lastHeaderHeight int64
	for start := 0; start < len(headers); start += maxHeadersPerTx {
		end := min(start+maxHeadersPerTx, len(headers))
		txHash, err := n.SubmitTx(reporter.SignMsgWithGas(headerGasLimit, &btclctypes.MsgInsertHeaders{
			Signer:  reporter.Address.String(),
			Headers: headers[start:end],
		}))
		require.NoError(t, err)
		n.WaitUntilBtcHeight(tipResp.Height + uint32(end))
		response := n.QueryTxByHash(txHash).TxResponse
		require.Zero(t, response.Code, "%s", response.RawLog)
		lastHeaderHeight = response.Height
	}
	require.Positive(t, lastHeaderHeight)
	require.Eventually(t, func() bool {
		height, err := n.LatestBlockNumber()
		return err == nil && height > uint64(lastHeaderHeight)+2
	}, 2*time.Minute, time.Second, "chain halted after BTC tip %d in Babylon block %d", target, lastHeaderHeight)
}

// setBTCStakingTimingParams shortens only the test chain's timing window
// through v4.8 governance. It lets the E2E test reach natural expiration
// without hundreds of light-client headers, while the delegation is still
// genuinely created and activated before the v5 upgrade.
func setBTCStakingTimingParams(t *testing.T, n *tmanager.Node, validator *tmanager.ValidatorNode) {
	const (
		minStakingTime = 150
		unbondingTime  = 10
	)

	params := n.QueryBtcStakingParams()
	params.MinStakingTimeBlocks = minStakingTime
	params.UnbondingTimeBlocks = unbondingTime
	params.BtcActivationHeight++
	paramMsg := &bstypes.MsgUpdateParams{Authority: appparams.AccGov.String(), Params: *params}
	anyMsg, err := codectypes.NewAnyWithValue(paramMsg)
	require.NoError(t, err)
	proposal := &govtypes.MsgSubmitProposal{
		Messages:       []*codectypes.Any{anyMsg},
		InitialDeposit: []sdk.Coin{sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(1_000000))},
		Proposer:       validator.Wallet.Address.String(),
		Title:          "shorten BTC staking timing for v5 expiry E2E test",
		Summary:        "test setup",
	}

	validator.UpdateWalletAccSeqNumber(validator.Wallet.KeyName)
	validator.SubmitProposal(validator.Wallet.KeyName, proposal)
	validator.WaitForNextBlock()
	proposals := validator.QueryProposals()
	require.NotEmpty(t, proposals.Proposals)
	validator.Vote(validator.Wallet.KeyName, proposals.Proposals[len(proposals.Proposals)-1].Id, govtypes.VoteOption_VOTE_OPTION_YES)
	validator.WaitForNextBlock()
	require.Eventually(t, func() bool {
		updated := n.QueryBtcStakingParams()
		return updated.MinStakingTimeBlocks == minStakingTime &&
			updated.UnbondingTimeBlocks == unbondingTime &&
			updated.BtcActivationHeight == params.BtcActivationHeight
	}, time.Minute, time.Second, "BTC staking timing parameter update")
	// The version takes effect at the next BTC height. Move the simulated tip
	// there before building delegations with its shorter unbonding transaction.
	n.InsertNewEmptyBtcHeader(n.Tm.R)
}

func queryBTCStakingGauge(n *tmanager.Node, height uint64) (sdk.Coins, error) {
	var (
		resp *ictvtypes.QueryBTCStakingGaugeResponse
		err  error
	)
	n.IncentiveQuery(func(qc ictvtypes.QueryClient) {
		resp, err = qc.BTCStakingGauge(context.Background(), &ictvtypes.QueryBTCStakingGaugeRequest{Height: height})
	})
	if err != nil {
		return nil, err
	}
	return resp.Gauge.Coins, nil
}

// createGovPropAndPreUpgradeFunc builds the software upgrade proposal for the
// given plan and a pre-upgrade function that does nothing
func createGovPropAndPreUpgradeFunc(t *testing.T, valWallet *tmanager.WalletSender, upgradeName string, upgradeHeight int64) (*govtypes.MsgSubmitProposal, tmanager.PreUpgradeFunc) {
	upgradeMsg := &upgradetypes.MsgSoftwareUpgrade{
		Authority: "bbn10d07y265gmmuvt4z0w9aw880jnsr700jduz5f2",
		Plan: upgradetypes.Plan{
			Name:   upgradeName,
			Height: upgradeHeight,
			Info:   "Upgrade to " + upgradeName,
		},
	}

	anyMsg, err := codectypes.NewAnyWithValue(upgradeMsg)
	require.NoError(t, err)

	govMsg := &govtypes.MsgSubmitProposal{
		Messages:       []*codectypes.Any{anyMsg},
		InitialDeposit: []sdk.Coin{sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(1000000))},
		Proposer:       valWallet.Address.String(),
		Metadata:       "",
		Title:          upgradeName,
		Summary:        "upgrade",
		Expedited:      false,
	}

	preUpgradeFunc := func(nodes []*tmanager.Node) {}
	return govMsg, preUpgradeFunc
}
