package keeper

import (
	"github.com/babylonlabs-io/babylon/v5/x/btcstaking/types"
)

var _ types.QueryServer = Keeper{}
