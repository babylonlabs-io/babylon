package keeper

import (
	"github.com/babylonlabs-io/babylon/v5/x/finality/types"
)

var _ types.QueryServer = Keeper{}
