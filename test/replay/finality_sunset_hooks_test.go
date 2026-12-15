package replay

import (
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/babylonlabs-io/babylon/v4/testutil/datagen"
	ftypes "github.com/babylonlabs-io/babylon/v4/x/finality/types"
)

// TestSunsetBlockSettlesNothingThroughHooks: once the maximum is zero the
// power distribution is not processed, so the removal hooks never walk the
// finality providers of the last cache. x/incentive keys its reward trackers by
// the finality provider's Babylon address and records every delegation, while
// x/costaking only counts delegations whose finality provider was active. A
// delegator that incentive knows and costaking does not would otherwise be
// driven negative by the removal hook, which fails validation and panics the
// block on every node.
func TestSunsetBlockSettlesNothingThroughHooks(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	ctx := d.Ctx()
	height := uint64(ctx.BlockHeight())

	// a finality provider the cache of the last block reports as active
	fp, err := datagen.GenRandomFinalityProvider(r)
	require.NoError(t, err)
	d.App.BTCStakingKeeper.SetFinalityProvider(ctx, fp)
	sats := uint64(1_000_000)
	dist := ftypes.NewFinalityProviderDistInfo(fp)
	dist.TotalBondedSat = sats
	dist.IsTimestamped = true
	dc := ftypes.NewVotingPowerDistCache()
	dc.AddFinalityProviderDistInfo(dist)
	dc.NumActiveFps = 1
	dc.TotalVotingPower = sats
	d.App.FinalityKeeper.SetVotingPowerDistCache(ctx, height, dc)

	// stake that incentive holds under the finality provider's address and
	// costaking never counted
	del := datagen.GenRandomAddress()
	require.NoError(t, d.App.IncentiveKeeper.AddEventBtcDelegationActivated(ctx, height, fp.Address(), del, sats))

	// the upgrade handler's finality change
	params := d.App.FinalityKeeper.GetParams(ctx)
	params.MaxActiveFinalityProviders = 0
	require.NoError(t, d.App.FinalityKeeper.SetParams(ctx, params))

	// H: nothing is processed, the block is produced, and no costaking tracker
	// was created for the delegator
	d.GenerateNewBlockAssertExecutionSuccess()
	ctx = d.Ctx()
	require.Nil(t, d.App.FinalityKeeper.GetVotingPowerDistCache(ctx, height+1))
	_, found, err := d.App.CostakingKeeper.GetCostakerRewardsTrackerCheckFound(ctx, del)
	require.NoError(t, err)
	require.False(t, found, "the removal hook must not run at the sunset block")

	// H+1: nothing left to track
	d.GenerateNewBlockAssertExecutionSuccess()
	require.Nil(t, d.App.FinalityKeeper.GetVotingPowerDistCache(d.Ctx(), height+2))
}
