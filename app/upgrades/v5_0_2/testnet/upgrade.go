// Package testnet registers the Genesis testnet-only v5.0.2 rollout.
package testnet

import (
	"context"

	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/cosmos/cosmos-sdk/types/module"

	"github.com/babylonlabs-io/babylon/v5/app/keepers"
	"github.com/babylonlabs-io/babylon/v5/app/upgrades"
)

const UpgradeName = "v5.0.2"

// Upgrade coordinates the testnet binary rollout. It deliberately has no state
// migration: the binary changes only the lifecycle events emitted after the
// BTC-staking sunset.
var Upgrade = upgrades.Upgrade{
	UpgradeName:          UpgradeName,
	CreateUpgradeHandler: CreateUpgradeHandler,
}

func CreateUpgradeHandler(_ *module.Manager, _ module.Configurator, _ *keepers.AppKeepers) upgradetypes.UpgradeHandler {
	return func(_ context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		return fromVM, nil
	}
}
