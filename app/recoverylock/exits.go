package recoverylock

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/cosmos/cosmos-sdk/codec/address"
)

type exitShape struct {
	fields      []string
	lpTokens    []string
	destination string
	self        bool
}

const maxUnstakeBABY = "340282366920938463463374607431768211455"

var dexterLPTokens = []string{
	"bbn15q9kjusxw3f8ycsm4g9n8y8t2cr25r2c83k8ukltekfazp96ra3qdfr34m",
	"bbn16kac4jc6fzv7lct62yc5uxtf8pvyl8jwem6ygwkh88hm089rp9hsa8c0kp",
	"bbn1wppxecg5us8zkq39qyywyn2kc88jedzcly5vyln6f33l6hjd2xmsy3nvzm",
}

// Contract checksums identify the execute schemas whose exits are permitted.
var contractExits = map[string]map[string]exitShape{
	"11b4371efde2654e14b91fc3db05a2790221b9272d1897d7fd7caa2ac6663ed8": {
		"claim_rewards": {fields: []string{"lp_tokens"}},
		"withdraw":      {fields: []string{"amount", "lp_token"}},
	},
	"a7d949501909faba40a939c12c18f7c0f18ed71298c3ca04e9a766bf9ed854b0": {
		"withdraw_unstaked":             {},
		"withdraw_unstaked_for_batches": {fields: []string{"batch_ids"}},
	},
	"e5470a0fa225e9a66aabb4848e78deba99622a9e3ba1a629c6a0d38ea4650578": {
		"un_stake": {fields: []string{"baby_amount"}},
		"withdraw": {},
	},
	"8686a8eeb489f55cf518dd10e036f22444e46befbd703eb896f2e2b986e2a2c1": {
		"unbond":   {fields: []string{"amount", "lp_token"}, lpTokens: dexterLPTokens},
		"unlock":   {fields: []string{"lp_token"}, lpTokens: dexterLPTokens},
		"withdraw": {fields: []string{"lp_token"}, lpTokens: dexterLPTokens},
	},
	"0b752929083f7486f999943af6be17696bbc023dec658f288f15141fed221aea": {
		"withdraw_to": {fields: []string{"amount", "recipient"}, destination: "recipient", self: true},
	},
	// Cube Baby (code 27).
	"48360aecbc5a0d7ee0cc2acb4a6a9809e57e5ff2100ef480b438dcc5865139f9": {
		"transfer": {fields: []string{"amount", "recipient"}, destination: "recipient"},
	},
	// eBABY (code 32).
	"eb573070c669d60e7eada6efb3e3a6dadefbdeabe0316531d8ed038649447aa9": {
		"transfer": {fields: []string{"amount", "recipient"}, destination: "recipient"},
	},
	// Dexter LP (code 50).
	"6f54c1020a8fd4d0963c3a0691563ced131c98b05426ff5159164f01167cbc22": {
		"transfer": {fields: []string{"amount", "recipient"}, destination: "recipient"},
	},
}

func (a Ante) checkContractExit(checksum, payload []byte, signer []byte) error {
	decoded, err := strictJSON(payload)
	if err != nil {
		return err
	}
	msg, ok := decoded.(map[string]any)
	if !ok || len(msg) != 1 {
		return errors.New("contract recovery requires exactly one execute action")
	}
	action := slices.Sorted(maps.Keys(msg))[0]
	shape, allowed := contractExits[hex.EncodeToString(checksum)][action]
	fields, ok := msg[action].(map[string]any)
	if !allowed || !ok || !shape.validFields(fields) {
		return errors.New("contract execute shape is restricted by the recovery lock")
	}
	if shape.destination == "" {
		return nil
	}
	dst, ok := fields[shape.destination].(string)
	if !ok {
		return errors.New("contract recovery destination must be an address")
	}
	if !shape.self {
		signer = nil
	}
	return a.checkDestination(dst, signer)
}

func (s exitShape) validFields(fields map[string]any) bool {
	keys := slices.Sorted(maps.Keys(fields))
	if !slices.Equal(keys, s.fields) {
		return false
	}
	for _, key := range keys {
		value := fields[key]
		switch key {
		case "baby_amount":
			if value != maxUnstakeBABY {
				return false
			}
		case "amount":
			if !positiveUint128(value) {
				return false
			}
		case "spender", "operator":
			account, ok := value.(string)
			if !ok {
				return false
			}
			if _, err := address.NewBech32Codec(accountPrefix).StringToBytes(account); err != nil {
				return false
			}
		case "lp_token", "token_id":
			token, ok := value.(string)
			if !ok || token == "" || (len(s.lpTokens) > 0 && !slices.Contains(s.lpTokens, token)) {
				return false
			}
		case "lp_tokens":
			tokens, ok := value.([]any)
			if !ok || len(tokens) == 0 {
				return false
			}
			for _, t := range tokens {
				if token, ok := t.(string); !ok || token == "" {
					return false
				}
			}
		case "batch_ids":
			batches, ok := value.([]any)
			if !ok || len(batches) == 0 {
				return false
			}
			seen := make(map[uint64]struct{}, len(batches))
			for _, batch := range batches {
				n, ok := batch.(json.Number)
				if !ok {
					return false
				}
				id, err := strconv.ParseUint(n.String(), 10, 64)
				if err != nil {
					return false
				}
				if _, exists := seen[id]; exists {
					return false
				}
				seen[id] = struct{}{}
			}
		}
	}
	return true
}

func positiveUint128(value any) bool {
	s, ok := value.(string)
	if !ok || len(s) == 0 || len(s) > 39 || strings.IndexFunc(s, func(r rune) bool {
		return r < '0' || r > '9'
	}) >= 0 {
		return false
	}
	n, ok := new(big.Int).SetString(s, 10)
	return ok && n.Sign() > 0 && n.BitLen() <= 128
}
