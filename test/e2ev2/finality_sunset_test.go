package e2e2

import (
	"context"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	v47 "github.com/babylonlabs-io/babylon/v4/app/upgrades/v4_7"
	"github.com/babylonlabs-io/babylon/v4/test/e2ev2/tmanager"
	bstypes "github.com/babylonlabs-io/babylon/v4/x/btcstaking/types"
	checkpointingtypes "github.com/babylonlabs-io/babylon/v4/x/checkpointing/types"
	ftypes "github.com/babylonlabs-io/babylon/v4/x/finality/types"
	ictvtypes "github.com/babylonlabs-io/babylon/v4/x/incentive/types"
)

// TestFinalitySunsetMaxActiveFpsZero observes what happens to a chain with live
// BTC staking once finality.max_active_finality_providers is set to zero and
// IsFinalityActive treats that as "finality is off".
//
//  1. Start on the released binary, register two FPs, create three BTC
//     delegations, activate finality, vote, and confirm rewards flow.
//  2. Upgrade to the binary under test; confirm finality still works while the
//     param is above zero.
//  3. Set max_active_finality_providers = 0 by governance while FPs keep voting
//     two blocks behind the tip.
//  4. Observe: blocks keep being produced, no FP is active, no block after the
//     flip is indexed, the finalized height freezes, a vote on the last indexed
//     block is accepted but never tallied, a vote on a post-flip height is
//     rejected, FP rewards stop growing, BTC staking gauges of the last unpaid
//     heights stay in the incentive module, BABY delegation and epochs continue.
func TestFinalitySunsetMaxActiveFpsZero(t *testing.T) {
	t.Parallel()

	tm := tmanager.NewTmWithUpgrade(t, 0, "v4.6.0-testnet")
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
	babyDel := n.CreateWallet("babydel")
	wallets := []*tmanager.WalletSender{wFp1, wFp2, del1, del2, del3, babyDel}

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
	// Finality providers + BTC delegations on the released binary
	// =====================================================================
	fp1 := n.NewFpWithWallet(wFp1)
	fp1.CommitPubRand()
	fp2 := n.NewFpWithWallet(wFp2)
	fp2.CommitPubRand()
	n.CreateBtcDelegation(del1, fp1.PublicKey.MustToBTCPK())
	n.CreateBtcDelegation(del2, fp1.PublicKey.MustToBTCPK())
	n.CreateBtcDelegation(del3, fp2.PublicKey.MustToBTCPK())

	n.WaitUntilCurrentEpochIsSealedAndFinalized(1)
	activatedHeight := n.WaitFinalityIsActivated()
	require.Len(t, n.QueryBTCDelegations(bstypes.BTCDelegationStatus_ACTIVE), 3)

	fps := []*tmanager.FinalityProvider{fp1, fp2}
	fpAddrs := []string{fp1.Addr(), fp2.Addr()}
	sigTimeout := uint64(queryFinalityParams(t, n).FinalitySigTimeout)

	voteAllUntilCurrent(fps)
	n.WaitForNextBlocks(sigTimeout + 1)
	voteAllUntilCurrent(fps)
	n.WaitForNextBlocks(sigTimeout + 1)

	finalizedBeforeUpgrade := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED)
	require.GreaterOrEqual(t, finalizedBeforeUpgrade, activatedHeight)
	require.Len(t, queryActiveFpsAtHeight(t, n, latestHeight(t, n)), 2)
	rewardsBeforeUpgrade := n.QueryFinalityProviderRewards(fpAddrs)
	for _, addr := range fpAddrs {
		require.True(t, rewardsBeforeUpgrade[addr].IsAllPositive(), "fp %s has no rewards before upgrade", addr)
	}
	t.Logf("before upgrade: activated %d, last finalized %d, fp rewards %v", activatedHeight, finalizedBeforeUpgrade, rewardsBeforeUpgrade)

	// =====================================================================
	// Upgrade to the binary under test
	// =====================================================================
	govMsg, preUpgrade := createGovPropAndPreUpgradeFunc(t, chainVal.Wallet.WalletSender, v47.UpgradeName, 0)
	tm.Upgrade(govMsg, preUpgrade)

	// finality keeps working while max_active_finality_providers > 0
	voteAllUntilCurrent(fps)
	n.WaitForNextBlocks(sigTimeout + 1)
	voteAllUntilCurrent(fps)
	n.WaitForNextBlocks(sigTimeout + 1)

	finalizedAfterUpgrade := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED)
	require.Greater(t, finalizedAfterUpgrade, finalizedBeforeUpgrade)
	rewardsAfterUpgrade := n.QueryFinalityProviderRewards(fpAddrs)
	for _, addr := range fpAddrs {
		require.True(t, rewardsAfterUpgrade[addr].IsAllGT(rewardsBeforeUpgrade[addr]), "fp %s rewards did not grow after upgrade", addr)
	}
	t.Logf("after upgrade: last finalized %d, fp rewards %v", finalizedAfterUpgrade, rewardsAfterUpgrade)

	// =====================================================================
	// Flip: max_active_finality_providers = 0 by governance.
	// FPs keep voting two blocks behind the tip until the proposal passes.
	// =====================================================================
	fParams := queryFinalityParams(t, n)
	require.NotZero(t, fParams.MaxActiveFinalityProviders)
	fParams.MaxActiveFinalityProviders = 0
	passSeenAt := submitAndPassGovMsg(t, chainVal,
		&ftypes.MsgUpdateParams{Authority: appparams.AccGov.String(), Params: fParams},
		"finality sunset: max_active_finality_providers = 0",
		func() {
			tip := latestHeight(t, n)
			for _, fp := range fps {
				voteUntil(fp, tip-2)
			}
		},
	)
	require.Zero(t, queryFinalityParams(t, n).MaxActiveFinalityProviders)
	ictvAddr := authtypes.NewModuleAddress(ictvtypes.ModuleName).String()
	t.Logf("proposal seen passed at height %d, incentive module balance %v", passSeenAt, n.QueryAllBalances(ictvAddr))

	// =====================================================================
	// Consequences
	// =====================================================================
	// 1. the chain keeps producing blocks
	n.WaitForNextBlocks(sigTimeout + 2)
	tip := latestHeight(t, n)

	// the last indexed block is the last one processed by the finality
	// EndBlocker: everything after it ran with finality inactive
	lastIndexed := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_ANY)
	lastFinalized := queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED)
	require.Less(t, lastIndexed, passSeenAt)
	require.Less(t, lastFinalized, lastIndexed)
	t.Logf("finality EndBlocker stopped after height %d (last finalized %d), chain tip is %d", lastIndexed, lastFinalized, tip)

	// 2. nobody is active at new heights
	require.Empty(t, queryActiveFpsAtHeight(t, n, tip))

	// 3. no block after the flip is indexed
	for _, h := range []uint64{lastIndexed + 1, tip - 1} {
		_, err := queryIndexedBlock(n, h)
		require.Error(t, err, "block %d should not be indexed after the flip", h)
	}

	// 4. the finalized height is frozen
	n.WaitForNextBlocks(sigTimeout + 1)
	require.Equal(t, lastFinalized, queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_FINALIZED))
	require.Equal(t, lastIndexed, queryLastBlockHeight(t, n, ftypes.QueriedBlockStatus_ANY))

	// 5. a vote on the last indexed block is accepted (the FP still had power
	//    there) but never tallied; a vote on a post-flip height is rejected
	//    because the block is not indexed
	if fp1.LastBlockHeightVoted < lastIndexed {
		code, rawLog := submitVoteAt(fp1, lastIndexed)
		require.Zero(t, code, "vote on indexed height %d rejected: %s", lastIndexed, rawLog)
	}
	require.Contains(t, queryVotesAtHeight(t, n, lastIndexed), fp1.PublicKey.MarshalHex())
	ib, err := queryIndexedBlock(n, lastIndexed)
	require.NoError(t, err)
	require.False(t, ib.Finalized, "block %d must stay unfinalized, nothing tallies anymore", lastIndexed)

	postFlipHeight := tip - 1
	code, rawLog := submitVoteAt(fp2, postFlipHeight)
	require.NotZero(t, code, "vote on post-flip height %d should be rejected", postFlipHeight)
	t.Logf("vote on post-flip height %d rejected with code %d: %s", postFlipHeight, code, rawLog)

	// 6. FP rewards stop growing
	rewardsA := n.QueryFinalityProviderRewards(fpAddrs)
	n.WaitForNextBlocks(sigTimeout + 1)
	rewardsB := n.QueryFinalityProviderRewards(fpAddrs)
	require.Equal(t, rewardsA, rewardsB, "fp rewards must not change after the flip")
	t.Logf("fp rewards frozen at %v", rewardsB)

	// 7. BTC staking gauges of the last unpaid heights are stranded, while an
	//    older paid height was pruned. Post-flip gauges keep being created.
	stranded := sdk.NewCoins()
	for h := lastFinalized - sigTimeout + 1; h <= lastIndexed; h++ {
		coins, err := queryBTCStakingGauge(n, h)
		if err != nil {
			t.Logf("gauge at %d: %v", h, err)
			continue
		}
		stranded = stranded.Add(coins...)
		t.Logf("gauge at %d still holds %v", h, coins)
	}
	require.True(t, stranded.IsAllPositive(), "expected unpaid gauges between the last paid height and the flip")
	_, err = queryBTCStakingGauge(n, lastFinalized-2*sigTimeout)
	require.Error(t, err, "gauge of a paid height should have been pruned")
	postFlipGauge, err := queryBTCStakingGauge(n, tip)
	require.NoError(t, err)
	t.Logf("stranded gauges total %v; post-flip gauge at %d holds %v and will never be distributed", stranded, tip, postFlipGauge)
	t.Logf("incentive module balance now %v", n.QueryAllBalances(ictvAddr))

	// 8. BABY staking, epochs and BTC checkpointing continue
	n.WrappedDelegate(babyDel.KeyName, chainVal.Wallet.ValidatorAddress, sdkmath.NewInt(1_000000))
	epochBefore := n.QueryCurrentEpoch().CurrentEpoch
	n.WaitForEpochEnd()
	require.Greater(t, n.QueryCurrentEpoch().CurrentEpoch, epochBefore)
	n.WaitUntilCurrentEpochIsSealedAndFinalized(queryLastFinalizedCheckpointEpoch(t, n) + 1)

	// 9. history is intact and nobody got jailed (liveness is off)
	require.Equal(t, activatedHeight, n.QueryActivatedHeight())
	for _, fp := range fps {
		require.False(t, n.QueryFinalityProvider(fp.PublicKey.MarshalHex()).Jailed)
	}
}

func voteAllUntilCurrent(fps []*tmanager.FinalityProvider) {
	for _, fp := range fps {
		fp.AddFinalityVoteUntilCurrentHeight()
	}
}

// voteUntil votes every height up to target without verifying each tx
func voteUntil(fp *tmanager.FinalityProvider, target uint64) {
	verify := fp.VerifySentTx
	fp.VerifySentTx = false
	for fp.LastBlockHeightVoted < target {
		fp.AddFinalityVote()
	}
	fp.VerifySentTx = verify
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

// queryLastBlockHeight returns the highest indexed block height with the given
// status, or zero when there is none
// queryLastFinalizedCheckpointEpoch returns the epoch of the last BTC-finalized checkpoint
func queryLastFinalizedCheckpointEpoch(t *testing.T, n *tmanager.Node) uint64 {
	var resp *checkpointingtypes.QueryLastCheckpointWithStatusResponse
	n.CheckpointingQuery(func(qc checkpointingtypes.QueryClient) {
		var err error
		resp, err = qc.LastCheckpointWithStatus(context.Background(), &checkpointingtypes.QueryLastCheckpointWithStatusRequest{
			Status: checkpointingtypes.Finalized,
		})
		require.NoError(t, err)
	})
	return resp.RawCheckpoint.EpochNum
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

func queryIndexedBlock(n *tmanager.Node, height uint64) (*ftypes.IndexedBlock, error) {
	var (
		resp *ftypes.QueryBlockResponse
		err  error
	)
	n.FinalityQuery(func(qc ftypes.QueryClient) {
		resp, err = qc.Block(context.Background(), &ftypes.QueryBlockRequest{Height: height})
	})
	if err != nil {
		return nil, err
	}
	return resp.Block, nil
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

func queryVotesAtHeight(t *testing.T, n *tmanager.Node, height uint64) []string {
	var resp *ftypes.QueryVotesAtHeightResponse
	n.FinalityQuery(func(qc ftypes.QueryClient) {
		var err error
		resp, err = qc.VotesAtHeight(context.Background(), &ftypes.QueryVotesAtHeightRequest{Height: height})
		require.NoError(t, err)
	})
	voters := make([]string, 0, len(resp.BtcPks))
	for _, pk := range resp.BtcPks {
		voters = append(voters, pk.MarshalHex())
	}
	return voters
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

// submitAndPassGovMsg submits msg as a governance proposal, votes yes, runs
// whileWaiting on every poll until it passes, and returns the height at which
// the pass was observed.
func submitAndPassGovMsg(t *testing.T, chainVal *tmanager.ValidatorNode, msg sdk.Msg, title string, whileWaiting func()) uint64 {
	anyMsg, err := types.NewAnyWithValue(msg)
	require.NoError(t, err)

	govMsg := &govtypes.MsgSubmitProposal{
		Messages:       []*types.Any{anyMsg},
		InitialDeposit: []sdk.Coin{sdk.NewCoin(appparams.DefaultBondDenom, sdkmath.NewInt(1000000))},
		Proposer:       chainVal.Wallet.Address.String(),
		Title:          title,
		Summary:        title,
	}

	chainVal.UpdateWalletAccSeqNumber(chainVal.Wallet.KeyName)
	_, tx := chainVal.Wallet.SubmitMsgs(govMsg)
	require.NotNil(t, tx, "proposal tx should not be nil")
	chainVal.WaitForNextBlock()

	propsResp := chainVal.QueryProposals()
	require.NotEmpty(t, propsResp.Proposals)
	proposalID := propsResp.Proposals[len(propsResp.Proposals)-1].Id

	_, voteTx := chainVal.Wallet.SubmitMsgs(&govtypes.MsgVote{
		ProposalId: proposalID,
		Voter:      chainVal.Wallet.Address.String(),
		Option:     govtypes.VoteOption_VOTE_OPTION_YES,
	})
	require.NotNil(t, voteTx, "vote tx should not be nil")

	var passHeight uint64
	chainVal.WaitForCondition(func() bool {
		whileWaiting()
		for _, p := range chainVal.QueryProposals().Proposals {
			if p.Id != proposalID {
				continue
			}
			switch p.Status {
			case govtypes.ProposalStatus_PROPOSAL_STATUS_PASSED:
				passHeight = latestHeight(t, chainVal.Node)
				return true
			case govtypes.ProposalStatus_PROPOSAL_STATUS_FAILED, govtypes.ProposalStatus_PROPOSAL_STATUS_REJECTED:
				require.Failf(t, "proposal did not pass", "%s: status %s, reason %q", title, p.Status, p.FailedReason)
			}
		}
		return false
	}, "waiting for proposal to pass: "+title)
	require.Positive(t, passHeight)
	return passHeight
}
