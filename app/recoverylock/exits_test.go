package recoverylock

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/stretchr/testify/require"
)

func TestContractExitShapes(t *testing.T) {
	signer := bytes.Repeat([]byte{1}, 20)
	recovery := bytes.Repeat([]byte{2}, 20)
	other := bytes.Repeat([]byte{3}, 20)
	c := address.NewBech32Codec(accountPrefix)
	self, err := c.BytesToString(signer)
	require.NoError(t, err)
	target, err := c.BytesToString(recovery)
	require.NoError(t, err)
	wrong, err := c.BytesToString(other)
	require.NoError(t, err)
	a := Ante{Config: &Config{recovery: recovery}}

	for _, tc := range contractExitCases(self, target, wrong) {
		t.Run(tc.name, func(t *testing.T) {
			checksum, err := hex.DecodeString(tc.checksum)
			require.NoError(t, err)
			if tc.allowed != "" {
				require.NoError(t, a.checkContractExit(checksum, []byte(tc.allowed), signer))
			}
			require.Error(t, a.checkContractExit(checksum, []byte(tc.refused), signer))
			require.Error(t, a.checkContractExit(checksum, []byte(`{"withdraw":{},"withdraw":{}}`), signer))
			require.Error(t, a.checkContractExit(make([]byte, 32), []byte(tc.allowed), signer))
		})
	}
	for _, payload := range []string{
		fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, target),
		fmt.Sprintf(`{"transfer_nft":{"token_id":"1","recipient":%q}}`, target),
		fmt.Sprintf(`{"decrease_allowance":{"amount":"1","spender":%q}}`, wrong),
		fmt.Sprintf(`{"revoke":{"token_id":"1","spender":%q}}`, wrong),
		fmt.Sprintf(`{"revoke_all":{"operator":%q}}`, wrong),
	} {
		require.Error(t, a.checkContractExit(nil, []byte(payload), signer))
	}
	require.Error(t, a.checkContractExit(nil, []byte(fmt.Sprintf(`{"transfer_nft":{"token_id":"1","recipient":%q}}`, wrong)), signer))
}

func contractExitCases(self, target, wrong string) []struct{ name, checksum, allowed, refused string } {
	return []struct {
		name, checksum, allowed, refused string
	}{
		{
			"eBABY hub", "b3e4eeb82c9cfda39f507da55ef2dae6804c303761b66d2fca8fea7252957b2b",
			"",
			fmt.Sprintf(`{"unbond":{"amount":"10000","recipient":{"on_chain":{"address":%q}}}}`, self),
		},
		{
			"Tower", "11b4371efde2654e14b91fc3db05a2790221b9272d1897d7fd7caa2ac6663ed8",
			`{"withdraw":{"amount":"1","lp_token":"factory/lp/token"}}`,
			`{"withdraw":{"amount":"1","lp_token":"factory/lp/token","recipient":"other"}}`,
		},
		{
			"Cube", "a7d949501909faba40a939c12c18f7c0f18ed71298c3ca04e9a766bf9ed854b0",
			`{"withdraw_unstaked_for_batches":{"batch_ids":[1]}}`,
			`{"withdraw_unstaked_for_batches":{"batch_ids":[1],"recipient":"other"}}`,
		},
		{
			"Cube claim", "a7d949501909faba40a939c12c18f7c0f18ed71298c3ca04e9a766bf9ed854b0",
			`{"withdraw_unstaked":{}}`,
			`{"unstake":{"amount":"1"}}`,
		},
		{
			"eBABY hub settlement", "b3e4eeb82c9cfda39f507da55ef2dae6804c303761b66d2fca8fea7252957b2b",
			"", `{"process_batch_withdrawal":{"id":51,"salt":[]}}`,
		},
		{
			"Cube duplicate batches", "a7d949501909faba40a939c12c18f7c0f18ed71298c3ca04e9a766bf9ed854b0",
			"", `{"withdraw_unstaked_for_batches":{"batch_ids":[1,1]}}`,
		},
		{
			"Cube amount override", "a7d949501909faba40a939c12c18f7c0f18ed71298c3ca04e9a766bf9ed854b0",
			"", `{"withdraw_unstaked_for_batches":{"batch_ids":[1],"amount":"1"}}`,
		},
		{
			"b14g unstake", "e5470a0fa225e9a66aabb4848e78deba99622a9e3ba1a629c6a0d38ea4650578",
			`{"un_stake":{"baby_amount":"340282366920938463463374607431768211455"}}`,
			`{"un_stake":{"baby_amount":"1"}}`,
		},
		{
			"b14g withdraw", "e5470a0fa225e9a66aabb4848e78deba99622a9e3ba1a629c6a0d38ea4650578",
			`{"withdraw":{}}`, fmt.Sprintf(`{"withdraw":{"recipient":%q}}`, wrong),
		},
		{
			"b14g unstake recipient", "e5470a0fa225e9a66aabb4848e78deba99622a9e3ba1a629c6a0d38ea4650578",
			"", fmt.Sprintf(`{"un_stake":{"baby_amount":"340282366920938463463374607431768211455","recipient":%q}}`, wrong),
		},
		{
			"Dexter rewards", "8686a8eeb489f55cf518dd10e036f22444e46befbd703eb896f2e2b986e2a2c1",
			`{"withdraw":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m"}}`,
			fmt.Sprintf(`{"withdraw":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m","recipient":%q}}`, wrong),
		},
		{
			"Dexter unbond", "8686a8eeb489f55cf518dd10e036f22444e46befbd703eb896f2e2b986e2a2c1",
			`{"unbond":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m","amount":"20090892625457771058"}}`,
			`{"unbond":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m"}}`,
		},
		{
			"Dexter unlock", "8686a8eeb489f55cf518dd10e036f22444e46befbd703eb896f2e2b986e2a2c1",
			`{"unlock":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m"}}`,
			`{"unlock":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m","amount":"1"}}`,
		},
		{
			"Dexter unverified LP", "8686a8eeb489f55cf518dd10e036f22444e46befbd703eb896f2e2b986e2a2c1",
			"", fmt.Sprintf(`{"withdraw":{"lp_token":%q}}`, wrong),
		},
		{
			"Dexter instant unlock", "8686a8eeb489f55cf518dd10e036f22444e46befbd703eb896f2e2b986e2a2c1",
			"", `{"instant_unlock":{"lp_token":"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m"}}`,
		},
		{
			"SatLayer", "0b752929083f7486f999943af6be17696bbc023dec658f288f15141fed221aea",
			fmt.Sprintf(`{"withdraw_to":{"amount":"1","recipient":%q}}`, self),
			fmt.Sprintf(`{"withdraw_to":{"amount":"1","recipient":%q}}`, wrong),
		},
		{
			"eBABY", "eb573070c669d60e7eada6efb3e3a6dadefbdeabe0316531d8ed038649447aa9",
			fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, target),
			fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, self),
		},
		{
			"Cube Baby", "48360aecbc5a0d7ee0cc2acb4a6a9809e57e5ff2100ef480b438dcc5865139f9",
			fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, target),
			fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, self),
		},
		{
			"Dexter LP", "6f54c1020a8fd4d0963c3a0691563ced131c98b05426ff5159164f01167cbc22",
			fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, target),
			fmt.Sprintf(`{"transfer":{"amount":"1","recipient":%q}}`, self),
		},
	}
}
