package e2e2

import (
	"testing"

	"github.com/stretchr/testify/require"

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
