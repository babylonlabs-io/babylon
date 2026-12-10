//go:build e2e
// +build e2e

package e2e

import (
	"testing"

	"github.com/stretchr/testify/suite"
)

// IBCTransferTestSuite tests IBC transfer end-to-end
func TestIBCTranferTestSuite(t *testing.T) {
	suite.Run(t, new(IBCTransferTestSuite))
}

// TestBTCTimestampingTestSuite tests BTC timestamping protocol end-to-end
func TestBTCTimestampingTestSuite(t *testing.T) {
	suite.Run(t, new(BTCTimestampingTestSuite))
}

// ICATestSuite tests ICA end-to-end
func TestICATestSuite(t *testing.T) {
	suite.Run(t, new(ICATestSuite))
}

// TestEpochingSpamPreventionTestSuite tests epoching spam prevention end-to-end
func TestEpochingSpamPreventionTestSuite(t *testing.T) {
	suite.Run(t, new(EpochingSpamPreventionTestSuite))
}

// TestValidatorJailingTestSuite tests validator jailing scenario end-to-end
func TestValidatorJailingTestSuite(t *testing.T) {
	suite.Run(t, new(ValidatorJailingTestSuite))
}
