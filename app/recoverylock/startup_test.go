package recoverylock_test

import (
	"encoding/json"
	"testing"
	"time"

	"cosmossdk.io/log"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	simsutils "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	babylonapp "github.com/babylonlabs-io/babylon/v4/app"
	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	"github.com/babylonlabs-io/babylon/v4/app/recoverylock"
	"github.com/babylonlabs-io/babylon/v4/testutil/datagen"
	bbn "github.com/babylonlabs-io/babylon/v4/types"
	checkpointingtypes "github.com/babylonlabs-io/babylon/v4/x/checkpointing/types"
	epochtypes "github.com/babylonlabs-io/babylon/v4/x/epoching/types"
)

func TestRecoveryLockMainnetStartup(t *testing.T) {
	const chainID = "bbn-1"
	start := time.Unix(1_800_000_000, 0).UTC()
	listed, recovery := recoverylock.SetStartupTestTiming(t, 2, start.Add(time.Hour).Unix())
	owner, err := sdk.AccAddressFromBech32(listed)
	require.NoError(t, err)

	validators, signer, err := datagen.GenesisValidatorSetWithPrivSigner(1)
	require.NoError(t, err)
	app := babylonapp.NewBabylonApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, nil, 0,
		&signer, simsutils.AppOptionsMap{
			flags.FlagHome:       t.TempDir(),
			"btc-config.network": string(bbn.BtcSimnet),
		}, babylonapp.EmptyWasmOpts, baseapp.SetChainID(chainID))

	genesis := app.DefaultGenesis()
	codec := app.AppCodec()
	key := validators.GetGenesisKeys()[0]
	pk, err := codectypes.NewAnyWithValue(key.ValPubkey)
	require.NoError(t, err)
	bond := sdk.DefaultPowerReduction
	validator := stakingtypes.Validator{
		OperatorAddress:   key.ValidatorAddress,
		ConsensusPubkey:   pk,
		Status:            stakingtypes.Bonded,
		Tokens:            bond,
		DelegatorShares:   math.LegacyNewDecFromInt(bond),
		Commission:        stakingtypes.NewCommission(math.LegacyZeroDec(), math.LegacyOneDec(), math.LegacyOneDec()),
		MinSelfDelegation: math.OneInt(),
	}
	validatorAccount, err := sdk.ValAddressFromBech32(key.ValidatorAddress)
	require.NoError(t, err)
	operator := sdk.AccAddress(validatorAccount)
	staking := stakingtypes.NewGenesisState(stakingtypes.DefaultParams(), []stakingtypes.Validator{validator},
		[]stakingtypes.Delegation{stakingtypes.NewDelegation(operator.String(), key.ValidatorAddress, validator.DelegatorShares)})
	staking.Params.BondDenom = appparams.DefaultBondDenom
	genesis[stakingtypes.ModuleName] = codec.MustMarshalJSON(staking)
	genesis[checkpointingtypes.ModuleName] = codec.MustMarshalJSON(&checkpointingtypes.GenesisState{GenesisKeys: validators.GetGenesisKeys()})
	genesis[authtypes.ModuleName] = codec.MustMarshalJSON(authtypes.NewGenesisState(authtypes.DefaultParams(),
		[]authtypes.GenesisAccount{authtypes.NewBaseAccountWithAddress(owner), authtypes.NewBaseAccountWithAddress(operator)}))
	denom := appparams.DefaultBondDenom
	walletFunds := sdk.NewInt64Coin(denom, 10)
	bondFunds := sdk.NewCoin(denom, bond)
	genesis[banktypes.ModuleName] = codec.MustMarshalJSON(banktypes.NewGenesisState(banktypes.DefaultParams(),
		[]banktypes.Balance{
			{Address: listed, Coins: sdk.NewCoins(walletFunds)},
			{Address: authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String(), Coins: sdk.NewCoins(bondFunds)},
		}, sdk.NewCoins(walletFunds.Add(bondFunds)), nil, nil))

	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	consensus := *simsutils.DefaultConsensusParams
	consensus.Abci = &cmtproto.ABCIParams{VoteExtensionsEnableHeight: 1}
	_, err = app.InitChain(&abci.RequestInitChain{
		ChainId: chainID, Time: start, AppStateBytes: state, ConsensusParams: &consensus, InitialHeight: 1,
	})
	require.NoError(t, err)
	for height := int64(1); height <= 3; height++ {
		_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: start.Add(time.Duration(height) * time.Second)})
		require.NoError(t, err)
		_, err = app.Commit()
		require.NoError(t, err)
		require.Equal(t, height, app.LastBlockHeight())
	}

	ctx := app.NewUncachedContext(false, cmtproto.Header{ChainID: chainID, Height: 3, Time: start.Add(3 * time.Second)})
	ctx, _ = ctx.CacheContext()
	amount := sdk.NewCoins(sdk.NewInt64Coin(denom, 1))
	t.Run("bank message service enforces recovery destination", func(t *testing.T) {
		send := &banktypes.MsgSend{FromAddress: listed, ToAddress: operator.String(), Amount: amount}
		handler := app.MsgServiceRouter().Handler(send)
		require.NotNil(t, handler)
		_, err := handler(ctx, send)
		require.ErrorContains(t, err, "bank destination is restricted by the recovery lock")
		require.Equal(t, walletFunds, app.BankKeeper.GetBalance(ctx, owner, denom))
		send.ToAddress = recovery
		_, err = handler(ctx, send)
		require.NoError(t, err)
	})
	t.Run("dependent keeper rejects module debits", func(t *testing.T) {
		pool := app.AccountKeeper.GetModuleAddress(stakingtypes.BondedPoolName)
		before := app.BankKeeper.GetBalance(ctx, owner, denom)
		require.ErrorContains(t, app.BankKeeper.SendCoinsFromAccountToModule(ctx, owner, epochtypes.DelegatePoolModuleName, amount), "module debit of a listed account is restricted")
		require.ErrorContains(t, app.BankKeeper.DelegateCoinsFromAccountToModule(ctx, owner, stakingtypes.BondedPoolName, amount), "module debit of a listed account is restricted")
		require.ErrorContains(t, app.BankKeeper.DelegateCoins(ctx, owner, pool, amount), "module debit of a listed account is restricted")
		require.Equal(t, before, app.BankKeeper.GetBalance(ctx, owner, denom))
	})
}
