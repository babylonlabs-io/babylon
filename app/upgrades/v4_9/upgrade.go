// Package v4_9 sunsets BTC staking on Babylon Genesis in a single software
// upgrade: it removes every fee portion that flows to BTC stakers, finality
// providers, co-stakers and the validators' direct slice of co-staking
// rewards, and turns finality off by allowing no active finality provider.
// Blocks finalized but not yet rewarded stay unpaid.
//
// The binary carries the rest: it lowers x/mint's InitialInflationRate from
// 5.5% to the 2% that always went to BABY stakers, which the mint BeginBlocker
// applies on the first block after the upgrade, and it removes the messages
// that would create new BTC stake or finality providers from the message
// router, see app/blockedmsgs.
package v4_9

import (
	"context"

	"cosmossdk.io/math"
	store "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/cosmos/cosmos-sdk/types/module"

	"github.com/babylonlabs-io/babylon/v4/app/keepers"
	"github.com/babylonlabs-io/babylon/v4/app/upgrades"
)

const UpgradeName = "v4.9"

var Upgrade = upgrades.Upgrade{
	UpgradeName:          UpgradeName,
	CreateUpgradeHandler: CreateUpgradeHandler,
	StoreUpgrades: store.StoreUpgrades{
		Added:   []string{},
		Deleted: []string{},
	},
}

func CreateUpgradeHandler(mm *module.Manager, configurator module.Configurator, keepers *keepers.AppKeepers) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, plan upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		migrations, err := mm.RunMigrations(ctx, configurator, fromVM)
		if err != nil {
			return nil, err
		}

		if err := SunsetBTCStaking(ctx, keepers); err != nil {
			return nil, err
		}

		return migrations, nil
	}
}

// SunsetBTCStaking only sets parameters: no fee portion goes to BTC stakers,
// finality providers, co-stakers or the validators' direct co-staking slice
// anymore, and no finality provider can be active, which IsFinalityActive
// treats as finality being off. Rewarding ran
// for the last time in the EndBlocker of the previous block, with its usual
// lag of finality_sig_timeout blocks, so the few heights right before the
// upgrade are never rewarded.
func SunsetBTCStaking(ctx context.Context, k *keepers.AppKeepers) error {
	ictvParams := k.IncentiveKeeper.GetParams(ctx)
	ictvParams.BtcStakingPortion = math.LegacyZeroDec()
	ictvParams.FpPortion = math.LegacyZeroDec()
	if err := k.IncentiveKeeper.SetParams(ctx, ictvParams); err != nil {
		return err
	}
	costkParams := k.CostakingKeeper.GetParams(ctx)
	costkParams.CostakingPortion = math.LegacyZeroDec()
	costkParams.ValidatorsPortion = math.LegacyZeroDec()
	if err := k.CostakingKeeper.SetParams(ctx, costkParams); err != nil {
		return err
	}

	fParams := k.FinalityKeeper.GetParams(ctx)
	fParams.MaxActiveFinalityProviders = 0
	return k.FinalityKeeper.SetParams(ctx, fParams)
}
