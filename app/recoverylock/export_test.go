package recoverylock

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

func ConfigForEpochTesting(owner sdk.AccAddress, activation, expiry int64) *Config {
	return &Config{
		params: params{ActivationHeight: activation, ExpiryTime: expiry},
		listed: map[string]struct{}{string(owner): {}},
	}
}

// SetStartupTestTiming sets the consensus window on the embedded manifest for a test.
func SetStartupTestTiming(t *testing.T, activation, expiry int64) (listed, recovery string) {
	t.Helper()
	original := paramsFile
	t.Cleanup(func() { paramsFile = original })

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(paramsFile, &fields))
	fields["activation_height"] = json.RawMessage(strconv.FormatInt(activation, 10))
	fields["expiry_time"] = json.RawMessage(strconv.FormatInt(expiry, 10))
	var err error
	paramsFile, err = json.Marshal(fields)
	require.NoError(t, err)
	cfg := MustConfig(chainID)
	listed, _, _ = strings.Cut(string(listedFile), "\n")
	return listed, cfg.RecoveryAddress
}
