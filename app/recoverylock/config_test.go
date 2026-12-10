package recoverylock

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	"github.com/stretchr/testify/require"
)

func TestManifestKeysMatchStructTags(t *testing.T) {
	typ := reflect.TypeFor[params]()
	var keys []string
	for i := range typ.NumField() {
		keys = append(keys, typ.Field(i).Tag.Get("json"))
	}
	slices.Sort(keys)
	require.Equal(t, keys, paramKeys)
	require.Equal(t, appparams.Bech32PrefixAccAddr, accountPrefix)
}

func TestReleaseManifest(t *testing.T) {
	require.Nil(t, MustConfig("bbn-testnet"))
	manifest := bytes.Replace(paramsFile, []byte(`"SET_BEFORE_TAG"`), []byte("5290272"), 1)
	manifest = bytes.Replace(manifest, []byte(`"SET_BEFORE_TAG"`), []byte("1800000000"), 1)

	cfg, err := parseConfig(manifest, listedFile)
	require.NoError(t, err)
	require.Len(t, cfg.listed, 278)
	require.Len(t, cfg.payers, 2)

	var committed map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(paramsFile, &committed))
	if committed["activation_height"] != nil && bytes.Contains(paramsFile, []byte(unset)) {
		require.ErrorContains(t, ValidateReleaseManifest(), "must be set before release")
		require.Panics(t, func() { MustConfig(chainID) })
	} else {
		require.NoError(t, ValidateReleaseManifest())
	}

	_, err = parseConfig(bytes.Replace(manifest, []byte(`"test_values": false`), []byte(`"test_values": true`), 1), listedFile)
	require.ErrorContains(t, err, "disable test values")
	_, err = parseConfig(manifest, listedFile[:len(listedFile)-1])
	require.ErrorContains(t, err, "checksum mismatch")
	duplicate := bytes.Replace(manifest, []byte(`"list_count": 278`), []byte(`"list_count": 278, "list_count": 278`), 1)
	_, err = parseConfig(duplicate, listedFile)
	require.ErrorContains(t, err, "duplicate JSON key")
}
