package types

import (
	errorsmod "cosmossdk.io/errors"
)

// x/costaking module sentinel errors
var (
	ErrInvalidScoreRatioBtcByBaby = errorsmod.Register(ModuleName, 1102, "score ratio of btc to baby is invalid")
	ErrScoreRatioTooLow           = errorsmod.Register(ModuleName, 1103, "score ratio of btc to baby should be higher or equal 1")
	ErrInvalidCurrentRewards      = errorsmod.Register(ModuleName, 1104, "current rewards is invalid")
	ErrPercentageTooHigh          = errorsmod.Register(ModuleName, 1105, "percentage should be less or equal 1")
	ErrInvalidPercentage          = errorsmod.Register(ModuleName, 1106, "percentage is invalid")
	ErrInvalidPeriod              = errorsmod.Register(ModuleName, 1107, "period is invalid")
	ErrNegativeRewards            = errorsmod.Register(ModuleName, 1108, "negative rewards should not be possible")
	ErrInvalidCostakerRwdTracker  = errorsmod.Register(ModuleName, 1109, "costaker reward tracker is invalid")
	ErrCostakingSunset            = errorsmod.Register(ModuleName, 1110, "co-staking is sunset and its reward portions cannot be raised")
)
