package e2e2

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/ory/dockertest/v3/docker"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v5/app/params"
	v5 "github.com/babylonlabs-io/babylon/v5/app/upgrades/v5"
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

// TestBTCStakingSunsetRollingBinaryUpdate starts four v4.8 validators with BTC
// stake that earns rewards, then executes v5 with released v5.0.1 on every node.
// After two full epochs, validators replace their binaries one at a time, with
// at least one full epoch between replacements and no second upgrade plan.
// Each replacement must preserve consensus state and restore only future events.
// Remaining nodes update last, then a fresh FP status change must emit on all nodes.
func TestBTCStakingSunsetRollingBinaryUpdate(t *testing.T) {
	// Run alone: four validators and a full node share the Docker runner.
	tm := tmanager.NewTmWithUpgrade(t, 0, "v4.8.0-testnet", func(cfg *tmanager.ChainConfig) { cfg.ValidatorCount = 4 })
	chain := tm.Chains[tmanager.CHAIN_ID_BABYLON]
	chainVal := tm.ChainValidator()
	n := chain.Nodes[0]

	tm.Start()
	chainVal.WaitUntilBlkHeight(3)
	setBTCStakingTimingParams(t, n, chainVal)

	// Wallets
	wFp1, wFp2, wFp3 := n.CreateWallet("fp1"), n.CreateWallet("fp2"), n.CreateWallet("fp3")
	del1 := n.CreateWallet("del1")
	del2 := n.CreateWallet("del2")
	del3 := n.CreateWallet("del3")
	del4 := n.CreateWallet("del4") // its delegation is still pending at H
	late := n.CreateWallet("late") // tries to join after the sunset
	wallets := []*tmanager.WalletSender{wFp1, wFp2, wFp3, del1, del2, del3, del4, late}

	initAmt := sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(100_000000))
	keyNames := make([]string, 0, len(wallets))
	for _, w := range wallets {
		w.VerifySentTx = true
		n.SendCoins(w.Address.String(), sdk.NewCoins(initAmt))
		n.WaitForNextBlock()
		keyNames = append(keyNames, w.KeyName)
	}
	n.UpdateWalletAccSeqNumber(keyNames...)

	// Live BTC staking on the released binary
	fp1 := n.NewFpWithWallet(wFp1)
	fp1.CommitPubRand()
	fp2 := n.NewFpWithWallet(wFp2)
	fp2.CommitPubRand()
	fp3 := n.NewFpWithWallet(wFp3) // stays unslashed for the all-nodes-updated status event
	fp1PK := fp1.PublicKey.MustToBTCPK()
	del1Resp, del1SK := n.CreateBtcDelegation(del1, fp1PK) // unbonds after the upgrade
	n.CreateBtcDelegation(del2, fp1PK)
	// del3 activates before v5 and expires only when the test advances BTC.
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
	pendingMsg, pendingInfo := n.BuildSingleSigDelegationMsg(del4, pendingSK, fp2.PublicKey.MustToBTCPK(), int64(2*10e8), uint16(n.QueryBtcStakingParams().MinStakingTimeBlocks+20))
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
	for _, wallet := range []*tmanager.WalletSender{del1, del2, del3} {
		require.True(t, n.QueryIctvRewardGauges([]string{wallet.Addr()}, ictvtypes.BTC_STAKER)[wallet.Addr()].IsAllPositive(), "staker %s has no rewards before v5", wallet.KeyName)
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

	// Execute v5 with released v5.0.1; FPs vote until the old binary halts.
	// The reward lag leaves the last pre-upgrade finalized blocks unpaid.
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

	// Every node stays on released v5.0.1 for at least two full epochs.
	epochAfterV5 := n.QueryCurrentEpoch().CurrentEpoch
	n.WaitForEpochEnd()
	n.WaitForNextBlocks(2 * n.ChainConfig.EpochLength)
	require.GreaterOrEqual(t, n.QueryCurrentEpoch().CurrentEpoch, epochAfterV5+3)
	require.GreaterOrEqual(t, latestHeight(t, n)-appliedAt, 2*n.ChainConfig.EpochLength)

	// What the handler left behind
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

	// Inflation falls to 2%; the minter rebases on supply at the upgrade.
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

	// 3. Rewarding stops at H-1 with its timeout lag; later pre-v5 gauges stay
	// unpaid. Post-upgrade gauges are empty because the reward portion is zero.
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

	// 5. v5 rejects new BTC stake, FPs, and votes for post-sunset blocks.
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

	// 7. Pending stake can activate, existing stake can unbond, and BTC staking,
	// co-staking and FP rewards earned before v5 can still be withdrawn.
	require.Equal(t, "PENDING", n.QueryBTCDelegation(pendingHash).StatusDesc)
	pendingResp := n.ActivateBtcDelegation(del4, pendingHash)
	require.Less(t, del3Resp.EndHeight, pendingResp.EndHeight-pendingResp.UnbondingTime, "wave 2 must expire after wave 1's output timelock")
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

	// Each replacement must restore fresh events while old validators remain.
	rewardsAfter = n.QueryFinalityProviderRewards(fpAddrs)
	for i, delegation := range []*bstypes.BTCDelegationResponse{del3Resp, pendingResp} {
		updated := chain.Validators[i].Node
		epochAtSwitch := n.QueryCurrentEpoch().CurrentEpoch
		switchHeight := latestHeight(t, n)
		replaceNodeBinaryWithLatest(t, tm, updated)
		t.Logf("replaced validator %s binary at height %d without an upgrade plan", updated.Name, switchHeight)

		stakingTx, _, err := bbn.NewBTCTxFromHex(delegation.StakingTxHex)
		require.NoError(t, err)
		stakingTxHash := stakingTx.TxHash().String()
		require.Equal(t, "ACTIVE", n.QueryBTCDelegation(stakingTxHash).StatusDesc)
		eventStart := latestHeight(t, n) + 1
		// Expire under unslashed fp2 so slashing cannot hide a balance defect.
		advanceBTCTipTo(t, n, late, delegation.EndHeight-delegation.UnbondingTime)
		late.SubmitMsgs(&bstypes.MsgSelectiveSlashingEvidence{Signer: late.Addr(), RecoveredFpBtcSk: fps[i].BtcPrivKey.Serialize()})
		n.WaitForEpochEnd()
		n.WaitForNextBlocks(n.ChainConfig.EpochLength + 1)
		tip = latestHeight(t, n)
		require.GreaterOrEqual(t, n.QueryCurrentEpoch().CurrentEpoch, epochAtSwitch+2)
		require.Greater(t, tip-switchHeight, n.ChainConfig.EpochLength)
		expired := n.QueryBTCDelegation(stakingTxHash)
		require.Equal(t, "EXPIRED", expired.StatusDesc)
		require.Nil(t, expired.UndelegationResponse.DelegatorUnbondingInfoResponse)
		require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_EXPIRED), i+1)
		require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_ACTIVE), 2-i)

		for j, node := range chain.AllNodes() {
			require.Eventually(t, func() bool {
				height, err := node.LatestBlockNumber()
				if err != nil || height < tip {
					return false
				}
				if j > i {
					return true
				}
				commit, err := n.RpcClient.Commit(context.Background(), nil)
				if err == nil {
					for _, sig := range commit.SignedHeader.Commit.Signatures {
						if sig.BlockIDFlag == cmttypes.BlockIDFlagCommit && bytes.Equal(sig.ValidatorAddress, chain.Validators[j].Wallet.ConsKey.Comet.PubKey.Address()) {
							return true
						}
					}
				}
				return false
			}, 2*time.Minute, time.Second, "node %s stopped participating during replacement %d", node.Name, i+1)
			container, err := tm.Pool.Client.InspectContainer(node.ContainerResource().Container.ID)
			require.NoError(t, err)
			expectedImage, eventCount := tmanager.BabylonContainerNameBeforeUpgrade+":"+v5Tag, 0
			if j <= i { // AllNodes lists validators before the unchanged full node.
				expectedImage, eventCount = tmanager.BabylonContainerName+":latest", 1
				require.False(t, node.QueryValidator(chain.Validators[j].Wallet.ValidatorAddress).Jailed)
			}
			require.True(t, container.State.Running)
			require.Equal(t, expectedImage, container.Config.Image)
			requireBlocksHaveExpiredDelegationEvent(t, node, eventStart, tip, stakingTxHash, eventCount)
			requireBlocksHaveFinalityProviderStatusEvent(t, node, eventStart, tip, fps[i].PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_SLASHED, eventCount)
			if i == 1 { // The second replacement must not replay wave 1's events.
				firstCount := 0
				if j == 0 {
					firstCount = 1
				}
				requireBlocksHaveExpiredDelegationEvent(t, node, appliedAt, tip, del3Hash, firstCount)
				requireBlocksHaveFinalityProviderStatusEvent(t, node, appliedAt, tip, fp1.PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_SLASHED, firstCount)
			}
			info, err := node.RpcClient.ABCIInfo(context.Background())
			require.NoError(t, err)
			nextHeight := info.Response.LastBlockHeight + 1
			require.Eventually(t, func() bool {
				block, err := n.RpcClient.Block(context.Background(), &nextHeight)
				return err == nil && bytes.Equal(info.Response.LastBlockAppHash, block.Block.AppHash)
			}, time.Minute, time.Second, "node %s app hash diverged from released v5.0.1", node.Name)
			node.UpgradeQuery(func(qc upgradetypes.QueryClient) {
				plan, err := qc.CurrentPlan(context.Background(), &upgradetypes.QueryCurrentPlanRequest{})
				require.NoError(t, err)
				require.Nil(t, plan.Plan, "binary replacements must not schedule an upgrade")
			})
			require.Zero(t, node.QueryAppliedPlan("v5.0.2"), "rolling binary replacement must not apply another upgrade plan")
			require.Equal(t, appliedAt, uint64(node.QueryAppliedPlan(v5.UpgradeName)))
			require.Error(t, queryVotingPowerDist(node, tip))
			require.Empty(t, queryActiveFpsAtHeight(t, node, tip))
			require.Equal(t, rewardsAfter, node.QueryFinalityProviderRewards(fpAddrs))
			require.Equal(t, lastIndexed, queryLastBlockHeight(t, node, ftypes.QueriedBlockStatus_ANY))
			require.Equal(t, lastFinalized, queryLastBlockHeight(t, node, ftypes.QueriedBlockStatus_FINALIZED))
		}
		// The output timelock is not another Babylon lifecycle transition.
		advanceBTCTipTo(t, n, late, delegation.EndHeight)
		require.Equal(t, "EXPIRED", n.QueryBTCDelegation(stakingTxHash).StatusDesc)
		requireBlocksHaveExpiredDelegationEvent(t, updated, eventStart, latestHeight(t, updated), stakingTxHash, 1)
	}

	// Update the remaining validators and full node, then prove all validators
	// still participate and a fresh FP status change is emitted on every node.
	for _, node := range chain.AllNodes()[2:] {
		replaceNodeBinaryWithLatest(t, tm, node)
	}
	require.Eventually(t, func() bool {
		_, err := n.LatestBlockNumber()
		return err == nil
	}, 2*time.Minute, time.Second, "full node RPC did not restart")
	allUpdatedTip := latestHeight(t, n) + 4
	n.WaitUntilBlkHeight(uint32(allUpdatedTip))
	for _, node := range chain.AllNodes() {
		require.Eventually(t, func() bool {
			height, err := node.LatestBlockNumber()
			return err == nil && height >= allUpdatedTip
		}, 2*time.Minute, time.Second, "node %s did not catch up after all binaries updated", node.Name)
		container, err := tm.Pool.Client.InspectContainer(node.ContainerResource().Container.ID)
		require.NoError(t, err)
		require.True(t, container.State.Running)
		require.Equal(t, tmanager.BabylonContainerName+":latest", container.Config.Image)
		require.Equal(t, n.QueryBlock(int64(allUpdatedTip)).AppHash, node.QueryBlock(int64(allUpdatedTip)).AppHash)
	}
	n.UpdateWalletAccSeqNumber(keyNames...)
	n.WaitForNextBlocks(4)
	freshTip := latestHeight(t, n)
	commitHeight := int64(freshTip)
	require.Eventually(t, func() bool {
		commit, err := n.RpcClient.Commit(context.Background(), &commitHeight)
		if err != nil {
			return false
		}
		for _, validator := range chain.Validators {
			participated := false
			for _, sig := range commit.SignedHeader.Commit.Signatures {
				if sig.BlockIDFlag == cmttypes.BlockIDFlagCommit && bytes.Equal(sig.ValidatorAddress, validator.Wallet.ConsKey.Comet.PubKey.Address()) {
					participated = true
					break
				}
			}
			if !participated {
				return false
			}
		}
		return true
	}, time.Minute, time.Second, "all validators did not commit block %d after all binaries updated", freshTip)
	for _, validator := range chain.Validators {
		require.False(t, n.QueryValidator(validator.Wallet.ValidatorAddress).Jailed)
	}
	for _, node := range chain.AllNodes() {
		require.Eventually(t, func() bool {
			height, err := node.LatestBlockNumber()
			return err == nil && height >= freshTip
		}, 2*time.Minute, time.Second, "node %s did not catch up to fresh block %d", node.Name, freshTip)
		require.Equal(t, n.QueryBlock(int64(freshTip)).AppHash, node.QueryBlock(int64(freshTip)).AppHash)
	}

	statusEventStartHeight := latestHeight(t, n) + 1
	late.SubmitMsgs(&bstypes.MsgSelectiveSlashingEvidence{Signer: late.Addr(), RecoveredFpBtcSk: fp3.BtcPrivKey.Serialize()})
	n.WaitForNextBlocks(3)
	tip = latestHeight(t, n)
	require.Greater(t, tip, statusEventStartHeight)
	for _, node := range chain.AllNodes() {
		require.Eventually(t, func() bool {
			height, err := node.LatestBlockNumber()
			return err == nil && height >= tip
		}, 2*time.Minute, time.Second, "node %s did not catch up after final FP status change", node.Name)
		requireBlocksHaveFinalityProviderStatusEvent(t, node, statusEventStartHeight, tip, fp3.PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_SLASHED, 1)
		require.Equal(t, n.QueryBlock(int64(tip)).AppHash, node.QueryBlock(int64(tip)).AppHash)
	}
}

// TestBTCStakingSunsetUpgradeToLatest upgrades v4.8 directly to the latest binary
// with v5, without using v5.0.1. It verifies the sunset transition, continued
// block production, and post-sunset expiry and FP status events on every node.
func TestBTCStakingSunsetUpgradeToLatest(t *testing.T) {
	tm := tmanager.NewTmWithUpgrade(t, 0, "v4.8.0-testnet")
	chain := tm.Chains[tmanager.CHAIN_ID_BABYLON]
	chainVal := tm.ChainValidator()
	n := chain.Nodes[0]

	tm.Start()
	chainVal.WaitUntilBlkHeight(3)
	setBTCStakingTimingParams(t, n, chainVal)

	wFp1 := n.CreateWallet("fp1")
	wFp2 := n.CreateWallet("fp2")
	del := n.CreateWallet("del")
	reporter := n.CreateWallet("reporter")
	wallets := []*tmanager.WalletSender{wFp1, wFp2, del, reporter}
	initAmt := sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(100_000000))
	keyNames := make([]string, 0, len(wallets))
	for _, w := range wallets {
		w.VerifySentTx = true
		n.SendCoins(w.Address.String(), sdk.NewCoins(initAmt))
		n.WaitForNextBlock()
		keyNames = append(keyNames, w.KeyName)
	}
	n.UpdateWalletAccSeqNumber(keyNames...)

	fp1 := n.NewFpWithWallet(wFp1)
	fp1.CommitPubRand()
	fp2 := n.NewFpWithWallet(wFp2)
	delSK, _, err := datagen.GenRandomBTCKeyPair(n.Tm.R)
	require.NoError(t, err)
	delMsg, delInfo := n.BuildSingleSigDelegationMsg(
		del, delSK, fp1.PublicKey.MustToBTCPK(), int64(2*10e8),
		uint16(n.QueryBtcStakingParams().MinStakingTimeBlocks),
	)
	n.CreateBTCDelegation(del.KeyName, delMsg)
	n.WaitForNextBlock()
	delResp := n.ActivateBtcDelegation(del, delInfo.StakingTx.TxHash().String())
	delHash := delInfo.StakingTx.TxHash().String()
	delExpiryHeight := delResp.EndHeight - delResp.UnbondingTime
	require.Equal(t, "ACTIVE", n.QueryBTCDelegation(delHash).StatusDesc)
	n.WaitUntilCurrentEpochIsSealedAndFinalized(1)
	require.Positive(t, n.WaitFinalityIsActivated())

	upgradeHeight := latestHeight(t, n) + 25
	govMsg, preUpgrade := createGovPropAndPreUpgradeFunc(t, chainVal.Wallet.WalletSender, v5.UpgradeName, int64(upgradeHeight))
	tm.Upgrade(govMsg, preUpgrade, tmanager.BabylonContainerName, "latest")
	n.UpdateWalletAccSeqNumber(keyNames...)
	require.Equal(t, upgradeHeight, uint64(n.QueryAppliedPlan(v5.UpgradeName)))

	n.WaitForEpochEnd()
	n.WaitForNextBlocks(n.ChainConfig.EpochLength + 1)
	require.Zero(t, queryFinalityParams(t, n).MaxActiveFinalityProviders)
	for _, node := range chain.AllNodes() {
		requireBlocksHaveFinalityProviderStatusEvent(t, node, uint64(upgradeHeight), uint64(upgradeHeight), fp1.PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_INACTIVE, 1)
	}

	require.Equal(t, "ACTIVE", n.QueryBTCDelegation(delHash).StatusDesc)
	expiryEventStartHeight := latestHeight(t, n) + 1
	advanceBTCTipTo(t, n, reporter, delExpiryHeight)
	expired := n.QueryBTCDelegation(delHash)
	require.Equal(t, "EXPIRED", expired.StatusDesc)
	require.Nil(t, expired.UndelegationResponse.DelegatorUnbondingInfoResponse)
	slashEventStartHeight := latestHeight(t, n) + 1
	reporter.SubmitMsgs(&bstypes.MsgSelectiveSlashingEvidence{Signer: reporter.Addr(), RecoveredFpBtcSk: fp2.BtcPrivKey.Serialize()})
	n.WaitForNextBlocks(3)
	tip := latestHeight(t, n)
	require.Greater(t, tip, slashEventStartHeight)

	for _, node := range chain.AllNodes() {
		require.Eventually(t, func() bool {
			height, err := node.LatestBlockNumber()
			return err == nil && height >= tip
		}, 2*time.Minute, time.Second, "node %s did not catch up after direct latest upgrade", node.Name)
		container, err := tm.Pool.Client.InspectContainer(node.ContainerResource().Container.ID)
		require.NoError(t, err)
		require.True(t, container.State.Running)
		require.Equal(t, tmanager.BabylonContainerName+":latest", container.Config.Image)
		require.Equal(t, n.QueryBlock(int64(tip)).AppHash, node.QueryBlock(int64(tip)).AppHash)
		requireBlocksHaveExpiredDelegationEvent(t, node, expiryEventStartHeight, tip, delHash, 1)
		requireBlocksHaveFinalityProviderStatusEvent(t, node, slashEventStartHeight, tip, fp2.PublicKey.MarshalHex(), bstypes.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_SLASHED, 1)
		node.UpgradeQuery(func(qc upgradetypes.QueryClient) {
			plan, err := qc.CurrentPlan(context.Background(), &upgradetypes.QueryCurrentPlanRequest{})
			require.NoError(t, err)
			require.Nil(t, plan.Plan)
		})
		require.Zero(t, node.QueryAppliedPlan("v5.0.2"))
		require.Empty(t, queryActiveFpsAtHeight(t, node, tip))
		require.Error(t, queryVotingPowerDist(node, tip))
	}
}

func replaceNodeBinaryWithLatest(t *testing.T, tm *tmanager.TestManagerUpgrade, node *tmanager.Node) {
	t.Helper()
	require.NoError(t, tm.Pool.Client.StopContainer(node.ContainerResource().Container.ID, 30))
	require.NoError(t, node.RemoveResource())
	node.Container.Repository = tmanager.BabylonContainerName
	node.Container.Tag = "latest"
	node.Start()
}

// keepVotingUntil votes one block behind the tip until stopHeight or RPC failure.
// It avoids require calls in its goroutine while the test executes tm.Upgrade.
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

// tryVote submits a finality vote without assertions and returns false on error.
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

func requireBlocksHaveExpiredDelegationEvent(t *testing.T, n *tmanager.Node, firstHeight, lastHeight uint64, stakingTxHash string, expected int) {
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
	require.Equal(t, expected, matches, "node %s blocks %d-%d: EventBTCDelegationExpired for %s", n.Name, firstHeight, lastHeight, stakingTxHash)
}

func requireBlocksHaveFinalityProviderStatusEvent(t *testing.T, n *tmanager.Node, firstHeight, lastHeight uint64, fpPk string, status bstypes.FinalityProviderStatus, expected int) {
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
	require.Equal(t, expected, matches, "node %s blocks %d-%d: %s status event for %s", n.Name, firstHeight, lastHeight, status, fpPk)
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

// submitExpectingFailure returns the code and log from CheckTx rejection or
// failed execution; a message without a route must fail at CheckTx.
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

// setBTCStakingTimingParams uses v4.8 governance to shorten the test's expiry
// window; delegations still genuinely activate before v5.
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
	for _, voter := range n.Tm.Chains[tmanager.CHAIN_ID_BABYLON].Validators {
		voter.UpdateWalletAccSeqNumber(voter.Wallet.KeyName)
		voter.Vote(voter.Wallet.KeyName, proposals.Proposals[len(proposals.Proposals)-1].Id, govtypes.VoteOption_VOTE_OPTION_YES)
	}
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

// createGovPropAndPreUpgradeFunc builds the proposal and a no-op preparation.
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
