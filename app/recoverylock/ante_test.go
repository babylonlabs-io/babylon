package recoverylock

import (
	"bytes"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/stretchr/testify/require"
)

type feeEnvelope struct {
	sdk.Tx
	fee *txtypes.Fee
}

func (f feeEnvelope) GetProtoTx() *txtypes.Tx {
	return &txtypes.Tx{AuthInfo: &txtypes.AuthInfo{Fee: f.fee}}
}

func TestRecoveryFeeEnvelope(t *testing.T) {
	wallet := bytes.Repeat([]byte{1}, 20)
	payer := bytes.Repeat([]byte{2}, 20)
	other := bytes.Repeat([]byte{3}, 20)
	c := address.NewBech32Codec(accountPrefix)
	walletText, err := c.BytesToString(wallet)
	require.NoError(t, err)
	payerText, err := c.BytesToString(payer)
	require.NoError(t, err)
	otherText, err := c.BytesToString(other)
	require.NoError(t, err)

	a := Ante{Config: &Config{
		listed: map[string]struct{}{string(wallet): {}},
		payers: map[string]struct{}{string(payer): {}},
	}}
	fee := sdk.NewCoins(sdk.NewInt64Coin("ubbn", 1))
	for _, tc := range []struct {
		name, payer, granter string
		amount               sdk.Coins
		listed, ok           bool
	}{
		{"configured payer", payerText, "", fee, true, true},
		{"unconfigured payer", otherText, "", fee, true, false},
		{"implicit payer", "", "", fee, true, false},
		{"zero fee", payerText, "", nil, true, false},
		{"fee grant", payerText, otherText, fee, true, false},
		{"listed fee grant", otherText, walletText, fee, false, false},
		{"listed fee payer", walletText, "", fee, false, false},
		{"unlisted transaction", otherText, payerText, fee, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := a.checkFee(feeEnvelope{fee: &txtypes.Fee{
				Payer: tc.payer, Granter: tc.granter, Amount: tc.amount,
			}}, tc.listed)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
