package recoverylock

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/cosmos/cosmos-sdk/codec/address"
)

const (
	chainID            = "bbn-1"
	accountPrefix      = "bbn"
	unset              = "SET_BEFORE_TAG"
	productionRecovery = "bbn1atuap9kfnt6y8ykvn3437e7j3z8qffh3h4z239"
	productionPayerOne = "bbn1mhwea2pnk7td6pt44fwl2r8vx4nhm2dck0kfyz"
	productionPayerTwo = "bbn1m0rl5rjq8djmzm9heqzhwlxd8l7aj4v3m78fjc"
)

//go:embed params.json
var paramsFile []byte

//go:embed listed.txt
var listedFile []byte

type params struct {
	RecoveryAddress  string   `json:"recovery_address"`
	FeePayers        []string `json:"fee_payers"`
	ActivationHeight int64    `json:"activation_height"`
	ExpiryTime       int64    `json:"expiry_time"`
	ListSHA256       string   `json:"list_sha256"`
	ListCount        int      `json:"list_count"`
	TestValues       bool     `json:"test_values"`
}

var paramKeys = []string{
	"activation_height", "expiry_time", "fee_payers", "list_count",
	"list_sha256", "recovery_address", "test_values",
}

type Config struct {
	params
	listed   map[string]struct{}
	payers   map[string]struct{}
	recovery []byte
}

// MustConfig validates the production manifest on Babylon Genesis.
func MustConfig(id string) *Config {
	if id != chainID {
		return nil
	}
	cfg, err := productionConfig()
	if err != nil {
		panic(fmt.Errorf("recovery lock configuration: %w", err))
	}
	return cfg
}

// ValidateReleaseManifest checks the embedded production manifest.
func ValidateReleaseManifest() error {
	_, err := productionConfig()
	return err
}

func productionConfig() (*Config, error) {
	cfg, err := parseConfig(paramsFile, listedFile)
	if err != nil {
		return nil, err
	}
	payers := []string{productionPayerOne, productionPayerTwo}
	slices.Sort(payers)
	actual := slices.Clone(cfg.FeePayers)
	slices.Sort(actual)
	if cfg.RecoveryAddress != productionRecovery || !slices.Equal(actual, payers) {
		return nil, errors.New("manifest must use the Babylon Genesis recovery address and fee payers")
	}
	return cfg, nil
}

func parseConfig(manifest, list []byte) (*Config, error) {
	doc, err := strictJSON(manifest)
	if err != nil {
		return nil, err
	}
	fields, ok := doc.(map[string]any)
	if !ok || !slices.Equal(slices.Sorted(maps.Keys(fields)), paramKeys) {
		return nil, errors.New("invalid recovery lock manifest fields")
	}
	if fields["test_values"] != false {
		return nil, errors.New("recovery lock manifest must disable test values")
	}
	for _, key := range []string{"activation_height", "expiry_time"} {
		if fields[key] == unset {
			return nil, fmt.Errorf("%s must be set before release", key)
		}
	}
	var p params
	if err := json.Unmarshal(manifest, &p); err != nil {
		return nil, err
	}
	if p.ActivationHeight <= 0 || p.ExpiryTime <= 0 {
		return nil, errors.New("activation height and expiry must be positive")
	}
	sum := sha256.Sum256(list)
	if hex.EncodeToString(sum[:]) != p.ListSHA256 {
		return nil, errors.New("listed wallet checksum mismatch")
	}
	lines := strings.Split(strings.TrimSuffix(string(list), "\n"), "\n")
	if p.ListCount <= 0 || len(lines) != p.ListCount || !bytes.HasSuffix(list, []byte("\n")) {
		return nil, errors.New("invalid listed wallet count or format")
	}
	if len(p.FeePayers) != 2 {
		return nil, errors.New("two fee payers are required")
	}

	ac := address.NewBech32Codec(accountPrefix)
	seen := make(map[string]struct{}, len(lines)+len(p.FeePayers)+1)
	decode := func(value string) ([]byte, error) {
		a, err := ac.StringToBytes(value)
		if err != nil {
			return nil, err
		}
		canonical, err := ac.BytesToString(a)
		if err != nil {
			return nil, err
		}
		if canonical != value || len(a) != 20 {
			return nil, errors.New("listed wallets, recovery and fee payers must use canonical account addresses")
		}
		if _, exists := seen[string(a)]; exists {
			return nil, errors.New("duplicate recovery lock address")
		}
		seen[string(a)] = struct{}{}
		return a, nil
	}
	recovery, err := decode(p.RecoveryAddress)
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		params:   p,
		listed:   make(map[string]struct{}, len(lines)),
		payers:   make(map[string]struct{}, len(p.FeePayers)),
		recovery: recovery,
	}
	for _, line := range lines {
		a, err := decode(line)
		if err != nil {
			return nil, err
		}
		cfg.listed[string(a)] = struct{}{}
	}
	for _, payer := range p.FeePayers {
		a, err := decode(payer)
		if err != nil {
			return nil, err
		}
		cfg.payers[string(a)] = struct{}{}
	}
	return cfg, nil
}

func (c *Config) listedAddress(value string) bool {
	addr, err := address.NewBech32Codec(accountPrefix).StringToBytes(value)
	if err != nil {
		return false
	}
	_, listed := c.listed[string(addr)]
	return listed
}
