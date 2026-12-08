package e2e2

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdkmath "cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types/v1"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	"github.com/babylonlabs-io/babylon/v4/test/e2ev2/tmanager"
)

// TestUpgradeV48 checks block production after the security upgrade and node restarts.
func TestUpgradeV48(t *testing.T) {
	t.Parallel()

	tm := tmanager.NewTmWithUpgrade(t, 0, "v4.7.0-testnet")
	tm.Start()
	govMsg, preUpgrade := createGovPropAndPreUpgradeFunc(t, tm.ChainValidator().Wallet.WalletSender, "v4.8", 0)
	tm.Upgrade(govMsg, preUpgrade)

	chain := tm.Chains[tmanager.CHAIN_ID_BABYLON]
	for _, node := range chain.AllNodes() {
		require.Equal(t, chain.Config.UpgradePropHeight, node.QueryAppliedPlan("v4.8"))
		node.WaitUntilBlkHeight(uint32(chain.Config.UpgradePropHeight + 10))
		height, err := node.LatestBlockNumber()
		require.NoError(t, err)
		t.Logf("node %s producing blocks after v4.8: height %d", node.Name, height)
		require.NoError(t, node.RemoveResource())
		node.Start()
		node.WaitUntilBlkHeight(uint32(height + 10))
		t.Logf("node %s producing blocks after restart: reached height %d", node.Name, height+10)
	}
}

func createGovPropAndPreUpgradeFunc(t *testing.T, valWallet *tmanager.WalletSender, upgradeName string, upgradeHeight int64) (*govtypes.MsgSubmitProposal, tmanager.PreUpgradeFunc) {
	upgradeMsg := &upgradetypes.MsgSoftwareUpgrade{
		Authority: "bbn10d07y265gmmuvt4z0w9aw880jnsr700jduz5f2",
		Plan: upgradetypes.Plan{
			Name:   upgradeName,
			Height: upgradeHeight,
			Info:   "Upgrade to " + upgradeName,
		},
	}

	anyMsg, err := types.NewAnyWithValue(upgradeMsg)
	require.NoError(t, err)

	govMsg := &govtypes.MsgSubmitProposal{
		Messages:       []*types.Any{anyMsg},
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
