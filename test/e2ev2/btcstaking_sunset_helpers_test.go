package e2e2

import (
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/babylonlabs-io/babylon/v4/test/e2ev2/tmanager"
	ckpttypes "github.com/babylonlabs-io/babylon/v4/x/checkpointing/types"
	ftypes "github.com/babylonlabs-io/babylon/v4/x/finality/types"
	ictvtypes "github.com/babylonlabs-io/babylon/v4/x/incentive/types"
)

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
