package e2e2

import (
	"context"
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	v49 "github.com/babylonlabs-io/babylon/v4/app/upgrades/v4_9"
	"github.com/babylonlabs-io/babylon/v4/crypto/eots"
	"github.com/babylonlabs-io/babylon/v4/test/e2ev2/tmanager"
	"github.com/babylonlabs-io/babylon/v4/testutil/datagen"
	bbn "github.com/babylonlabs-io/babylon/v4/types"
	bstypes "github.com/babylonlabs-io/babylon/v4/x/btcstaking/types"
	ckpttypes "github.com/babylonlabs-io/babylon/v4/x/checkpointing/types"
	ftypes "github.com/babylonlabs-io/babylon/v4/x/finality/types"
	ictvtypes "github.com/babylonlabs-io/babylon/v4/x/incentive/types"
	minttypes "github.com/babylonlabs-io/babylon/v4/x/mint/types"
)

// TestBTCStakingSunsetUpgrade runs the whole BTC staking sunset as one software
// upgrade (v4.9) on a chain that starts on the released v4.8.0 binary with live
// BTC staking, and observes what the upgrade leaves behind:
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
//     Bitcoin and reports it, BTC staking, co-staking and FP rewards earned
//     before the upgrade are withdrawn, and BTC checkpointing goes on
func TestBTCStakingSunsetUpgrade(t *testing.T) {
	// not parallel: two voting FPs and three delegations make this the heaviest
	// chain in the package, and the full node it queries falls behind when it
	// shares the runner with every other e2e chain
	tm := tmanager.NewTmWithUpgrade(t, 0, "v4.8.0-testnet")
	chainVal := tm.ChainValidator()
	n := tm.Chains[tmanager.CHAIN_ID_BABYLON].Nodes[0]

	tm.Start()
	chainVal.WaitUntilBlkHeight(3)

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
	n.CreateBtcDelegation(del3, fp2.PublicKey.MustToBTCPK())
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
	// the epochs sealed while those were finalized stay unsubmitted until step 8
	lastFinalizedEpoch := queryLastFinalizedEpoch(t, n)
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
	t.Logf("before upgrade: activated %d, last finalized %d, fp rewards %v", activatedHeight, finalizedBefore, rewardsBefore)

	// =====================================================================
	// The sunset upgrade. FPs keep voting until the old binary halts, so the
	// last blocks before it are finalized but, with the reward lag, never paid.
	// =====================================================================
	upgradeHeight := latestHeight(t, n) + 25
	govMsg, preUpgrade := createGovPropAndPreUpgradeFunc(t, chainVal.Wallet.WalletSender, v49.UpgradeName, int64(upgradeHeight))
	voting := keepVotingUntil(fps, upgradeHeight-1)
	tm.Upgrade(govMsg, preUpgrade)
	<-voting
	// signing bumps the local sequence even when the halted node dropped the tx
	n.UpdateWalletAccSeqNumber(keyNames...)

	appliedAt := uint64(n.QueryAppliedPlan(v49.UpgradeName))
	require.Equal(t, upgradeHeight, appliedAt)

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

	// 8. BTC checkpointing continues: every epoch sealed since the last one
	//    finalized before the upgrade, the upgrade epoch included, is submitted
	//    to Bitcoin in order and finalized
	epochNow := n.QueryCurrentEpoch().CurrentEpoch
	n.WaitUntilCurrentEpochIsSealedAndFinalized(lastFinalizedEpoch + 1)
	require.GreaterOrEqual(t, queryLastFinalizedEpoch(t, n), epochNow)
	t.Logf("checkpoints finalized up to epoch %d, current epoch %d", queryLastFinalizedEpoch(t, n), epochNow)

	// and the finality module wrote nothing through all of it
	tip = latestHeight(t, n)
	require.Error(t, queryVotingPowerDist(n, tip))
	require.Equal(t, lastIndexed, queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_ANY))
	require.Equal(t, lastFinalized, queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED))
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

// queryMint goes through abci_query and the gogoproto unmarshal because the
// grpc codec cannot decode the mint module's bytes-typed LegacyDec fields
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

// queryLastFinalizedEpoch returns the epoch of the last checkpoint finalized on
// Bitcoin
func queryLastFinalizedEpoch(t *testing.T, n *tmanager.Node) uint64 {
	var epoch uint64
	n.CheckpointingQuery(func(qc ckpttypes.QueryClient) {
		resp, err := qc.LastCheckpointWithStatus(context.Background(), &ckpttypes.QueryLastCheckpointWithStatusRequest{Status: ckpttypes.Finalized})
		require.NoError(t, err)
		epoch = resp.RawCheckpoint.EpochNum
	})
	return epoch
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
