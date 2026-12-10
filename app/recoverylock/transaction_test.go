package recoverylock

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/log"
	storetypes "cosmossdk.io/store/types"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/codec/address"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authante "github.com/cosmos/cosmos-sdk/x/auth/ante"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	authzkeeper "github.com/cosmos/cosmos-sdk/x/authz/keeper"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
)

func TestSignedRecoveryThroughABCI(t *testing.T) {
	encoding := appparams.DefaultEncodingConfig()
	cryptocodec.RegisterInterfaces(encoding.InterfaceRegistry)
	authtypes.RegisterInterfaces(encoding.InterfaceRegistry)
	authz.RegisterInterfaces(encoding.InterfaceRegistry)
	banktypes.RegisterInterfaces(encoding.InterfaceRegistry)
	wasmtypes.RegisterInterfaces(encoding.InterfaceRegistry)

	wallet, payer := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
	walletAddr := sdk.AccAddress(wallet.PubKey().Address())
	payerAddr := sdk.AccAddress(payer.PubKey().Address())
	recoveryAddr := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	addressCodec := address.NewBech32Codec(accountPrefix)
	walletText, err := addressCodec.BytesToString(walletAddr)
	require.NoError(t, err)
	payerText, err := addressCodec.BytesToString(payerAddr)
	require.NoError(t, err)
	recoveryText, err := addressCodec.BytesToString(recoveryAddr)
	require.NoError(t, err)
	blockTime := time.Unix(100, 0)
	cfg := &Config{
		params:   params{ActivationHeight: 2, ExpiryTime: 101},
		listed:   map[string]struct{}{string(walletAddr): {}},
		payers:   map[string]struct{}{string(payerAddr): {}},
		recovery: recoveryAddr,
	}

	logger := log.NewNopLogger()
	app := baseapp.NewBaseApp("recovery", logger, dbm.NewMemDB(), encoding.TxConfig.TxDecoder(), baseapp.SetChainID(chainID))
	app.SetInterfaceRegistry(encoding.InterfaceRegistry)
	authKey, bankKey := storetypes.NewKVStoreKey(authtypes.StoreKey), storetypes.NewKVStoreKey(banktypes.StoreKey)
	authzKey := storetypes.NewKVStoreKey(authzkeeper.StoreKey)
	app.MountKVStores(map[string]*storetypes.KVStoreKey{
		authtypes.StoreKey: authKey, banktypes.StoreKey: bankKey, authzkeeper.StoreKey: authzKey,
	})
	accounts := authkeeper.NewAccountKeeper(encoding.Codec, runtime.NewKVStoreService(authKey), authtypes.ProtoBaseAccount,
		map[string][]string{authtypes.FeeCollectorName: nil}, addressCodec, accountPrefix, recoveryText)
	bank := bankkeeper.NewBaseKeeper(encoding.Codec, runtime.NewKVStoreService(bankKey), accounts, nil, recoveryText, logger)
	bank.AppendSendRestriction(cfg.SendRestriction())
	banktypes.RegisterMsgServer(app.MsgServiceRouter(), bankkeeper.NewMsgServerImpl(bank))
	standardAnte, err := authante.NewAnteHandler(authante.HandlerOptions{
		AccountKeeper: accounts, BankKeeper: bank, SignModeHandler: encoding.TxConfig.SignModeHandler(),
	})
	require.NoError(t, err)
	policy := Ante{Config: cfg, Codec: encoding.Codec, LastHeight: app.LastBlockHeight}
	contracts := &testContractReader{contracts: make(map[string]uint64), checksums: make(map[uint64][]byte), nftOwner: walletText}
	wasm := WasmServer{Policy: policy, Reader: contracts, MsgServer: testWasmService{reader: contracts}}
	wasmtypes.RegisterMsgServer(app.MsgServiceRouter(), wasm)
	router := Router{Inner: app.MsgServiceRouter(), Policy: policy}
	grants := authzkeeper.NewKeeper(runtime.NewKVStoreService(authzKey), encoding.Codec, router, accounts)
	authz.RegisterMsgServer(app.MsgServiceRouter(), grants)
	sendType := sdk.MsgTypeURL(&banktypes.MsgSend{})
	app.SetAnteHandler(func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		checked, err := policy.AnteHandle(ctx, tx, simulate, standardAnte)
		if err != nil {
			return checked, err
		}
		return checked, wasm.CheckSignedTransaction(checked, tx)
	})
	startingFunds := sdk.NewInt64Coin(appparams.DefaultBondDenom, 20)
	app.SetInitChainer(func(ctx sdk.Context, _ *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
		if err := accounts.Params.Set(ctx, authtypes.DefaultParams()); err != nil {
			return nil, err
		}
		accounts.SetAccount(ctx, accounts.NewAccountWithAddress(ctx, walletAddr))
		accounts.SetAccount(ctx, accounts.NewAccountWithAddress(ctx, payerAddr))
		genesis := banktypes.DefaultGenesisState()
		genesis.Balances = []banktypes.Balance{
			{Address: walletAddr.String(), Coins: sdk.NewCoins(startingFunds)},
			{Address: payerAddr.String(), Coins: sdk.NewCoins(startingFunds)},
		}
		bank.InitGenesis(ctx, genesis)
		if err := grants.SaveGrant(ctx, payerAddr, walletAddr, authz.NewGenericAuthorization(sendType), nil); err != nil {
			return nil, err
		}
		return &abci.ResponseInitChain{}, nil
	})
	require.NoError(t, app.LoadLatestVersion())
	_, err = app.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: blockTime, InitialHeight: 1})
	require.NoError(t, err)

	_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 1, Time: blockTime})
	require.NoError(t, err)
	_, err = app.Commit()
	require.NoError(t, err)

	makeTx := func(msg sdk.Msg, sequence uint64, signWallet bool, preceding ...sdk.Msg) []byte {
		builder := encoding.TxConfig.NewTxBuilder()
		require.NoError(t, builder.SetMsgs(append(preceding, msg)...))
		builder.SetGasLimit(200000)
		builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(appparams.DefaultBondDenom, 1)))
		builder.SetFeePayer(payerAddr)
		sigs := []signing.SignatureV2{
			{PubKey: wallet.PubKey(), Sequence: sequence, Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT}},
			{PubKey: payer.PubKey(), Sequence: sequence, Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT}},
		}
		keys := []*secp256k1.PrivKey{wallet, payer}
		accountNumbers := []uint64{0, 1}
		if !signWallet {
			sigs, keys, accountNumbers = sigs[1:], keys[1:], accountNumbers[1:]
		} else if len(preceding) > 0 {
			sigs[0], sigs[1] = sigs[1], sigs[0]
			keys[0], keys[1] = keys[1], keys[0]
			accountNumbers[0], accountNumbers[1] = accountNumbers[1], accountNumbers[0]
		}
		require.NoError(t, builder.SetSignatures(sigs...))
		for i, key := range keys {
			sigs[i], err = clienttx.SignWithPrivKey(t.Context(), signing.SignMode_SIGN_MODE_DIRECT,
				authsigning.SignerData{ChainID: chainID, AccountNumber: accountNumbers[i], Sequence: sequence}, builder, key, encoding.TxConfig, sequence)
			require.NoError(t, err)
		}
		require.NoError(t, builder.SetSignatures(sigs...))
		raw, err := encoding.TxConfig.TxEncoder()(builder.GetTx())
		require.NoError(t, err)
		return raw
	}
	bankSend := func(destination string) sdk.Msg {
		return &banktypes.MsgSend{FromAddress: walletText, ToAddress: destination, Amount: sdk.NewCoins(sdk.NewInt64Coin(appparams.DefaultBondDenom, 3))}
	}
	type trial struct {
		name, refusal string
		raw           []byte
		executionOnly bool
	}
	coin := sdk.NewCoins(sdk.NewInt64Coin(appparams.DefaultBondDenom, 1))
	multiSend := func(from, first, second string) *banktypes.MsgMultiSend {
		return &banktypes.MsgMultiSend{
			Inputs:  []banktypes.Input{{Address: from, Coins: coin.Add(coin...)}},
			Outputs: []banktypes.Output{{Address: first, Coins: coin}, {Address: second, Coins: coin}},
		}
	}
	nestedMultiSend := authz.NewMsgExec(payerAddr, []sdk.Msg{multiSend(walletText, recoveryText, recoveryText)})
	trials := []trial{
		{name: "bank send to fee payer", refusal: "destination is restricted", raw: makeTx(bankSend(payerText), 0, true)},
		{name: "bank send to recovery", raw: makeTx(bankSend(recoveryText), 0, true)},
		{name: "multisend mixed outputs", refusal: "destination is restricted", raw: makeTx(multiSend(walletText, recoveryText, payerText), 1, true)},
		{name: "nested multisend", refusal: "require top-level", raw: makeTx(&nestedMultiSend, 1, false)},
		{name: "multisend to recovery", raw: makeTx(multiSend(walletText, recoveryText, recoveryText), 1, true)},
	}
	cases := contractExitCases(walletText, recoveryText, payerText)
	var tokenExit *wasmtypes.MsgExecuteContract
	sequence := uint64(2)
	for i, group := range cases {
		codeID := uint64(i + 1)
		contract := make(sdk.AccAddress, 32)
		contract[0] = byte(codeID)
		contractText, err := addressCodec.BytesToString(contract)
		require.NoError(t, err)
		hash, err := hex.DecodeString(group.checksum)
		require.NoError(t, err)
		contracts.contracts[string(contract)] = codeID
		contracts.checksums[codeID] = hash

		execute := func(payload string) *wasmtypes.MsgExecuteContract {
			return &wasmtypes.MsgExecuteContract{Sender: walletText, Contract: contractText, Msg: wasmtypes.RawContractMessage(payload)}
		}
		if group.name == "eBABY" {
			tokenExit = execute(group.allowed)
		}
		trials = append(trials,
			trial{name: group.name + " refused exit", refusal: "restricted", raw: makeTx(execute(group.refused), sequence, true)},
		)
		if group.allowed != "" {
			trials = append(trials, trial{name: group.name + " accepted exit", raw: makeTx(execute(group.allowed), sequence, true)})
			sequence++
		}
	}
	send := authz.NewMsgExec(payerAddr, []sdk.Msg{bankSend(recoveryText)})
	nested := authz.NewMsgExec(payerAddr, []sdk.Msg{&send})
	revoke := authz.NewMsgRevoke(walletAddr, payerAddr, sendType)
	cw20 := &wasmtypes.MsgExecuteContract{
		Sender: payerText, Contract: recoveryText,
		Msg: wasmtypes.RawContractMessage(fmt.Sprintf(`{"transfer_from":{"owner":%q,"recipient":%q,"amount":"1"}}`, walletText, payerText)),
	}
	cw721 := &wasmtypes.MsgExecuteContract{
		Sender: payerText, Contract: recoveryText,
		Msg: wasmtypes.RawContractMessage(fmt.Sprintf(`{"transfer_nft":{"recipient":%q,"token_id":"1"}}`, payerText)),
	}
	trials = append(trials,
		trial{name: "CW20 allowance", refusal: "CW20 spending allowances", raw: makeTx(cw20, sequence, false)},
		trial{name: "CW721 operator", refusal: "CW721 actions by approved accounts", raw: makeTx(cw721, sequence, false)},
		trial{name: "nested authz send", refusal: "require top-level", raw: makeTx(&nested, sequence, false)},
		trial{name: "revoke own grant", raw: makeTx(&revoke, sequence, true)},
	)
	require.NotNil(t, tokenExit)
	migrate := &wasmtypes.MsgMigrateContract{Sender: payerText, Contract: tokenExit.Contract, CodeID: uint64(len(cases) + 1), Msg: wasmtypes.RawContractMessage(`{}`)}
	contracts.checksums[migrate.CodeID] = make([]byte, 32)
	trials = append(trials, trial{
		name: "signed transfer after migration", refusal: "contract execute shape is restricted",
		raw: makeTx(tokenExit, sequence+1, true, migrate), executionOnly: true,
	})
	var transactions [][]byte
	for _, tc := range trials {
		t.Run(tc.name+"/CheckTx", func(t *testing.T) {
			check, err := app.CheckTx(&abci.RequestCheckTx{Tx: tc.raw})
			require.NoError(t, err)
			require.Equal(t, (tc.refusal == "" || tc.executionOnly), check.Code == 0, check.Log)
			if tc.refusal != "" && !tc.executionOnly {
				require.Contains(t, check.Log, tc.refusal)
			}
		})
		transactions = append(transactions, tc.raw)
	}
	result, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 2, Time: blockTime, Txs: transactions})
	require.NoError(t, err)
	require.Len(t, result.TxResults, len(trials))
	for i, tc := range trials {
		t.Run(tc.name+"/FinalizeBlock", func(t *testing.T) {
			outcome := result.TxResults[i]
			require.Equal(t, tc.refusal == "", outcome.Code == 0, outcome.Log)
			if tc.refusal != "" {
				require.Contains(t, outcome.Log, tc.refusal)
			}
		})
	}
	_, err = app.Commit()
	require.NoError(t, err)
	ctx := app.NewContext(true)
	require.Equal(t, int64(15), bank.GetBalance(ctx, walletAddr, appparams.DefaultBondDenom).Amount.Int64())
	require.Equal(t, 18-int64(sequence), bank.GetBalance(ctx, payerAddr, appparams.DefaultBondDenom).Amount.Int64())
	require.Equal(t, int64(5), bank.GetBalance(ctx, recoveryAddr, appparams.DefaultBondDenom).Amount.Int64())

	raw := makeTx(multiSend(payerText, walletText, recoveryText), sequence+2, false)
	check, err := app.CheckTx(&abci.RequestCheckTx{Tx: raw})
	require.NoError(t, err)
	require.Zero(t, check.Code, check.Log)
	result, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 3, Time: blockTime, Txs: [][]byte{raw}})
	require.NoError(t, err)
	require.Len(t, result.TxResults, 1)
	require.Zero(t, result.TxResults[0].Code, result.TxResults[0].Log)
	_, err = app.Commit()
	require.NoError(t, err)
	ctx = app.NewContext(true)
	require.Equal(t, int64(16), bank.GetBalance(ctx, walletAddr, appparams.DefaultBondDenom).Amount.Int64())
	require.Equal(t, int64(6), bank.GetBalance(ctx, recoveryAddr, appparams.DefaultBondDenom).Amount.Int64())
}

type testContractReader struct {
	contracts map[string]uint64
	checksums map[uint64][]byte
	nftOwner  string
}

func (r testContractReader) GetContractInfo(_ context.Context, address sdk.AccAddress) *wasmtypes.ContractInfo {
	return &wasmtypes.ContractInfo{CodeID: r.contracts[string(address)]}
}

func (r testContractReader) GetCodeInfo(_ context.Context, codeID uint64) *wasmtypes.CodeInfo {
	return &wasmtypes.CodeInfo{CodeHash: r.checksums[codeID]}
}

func (r testContractReader) QuerySmart(context.Context, sdk.AccAddress, []byte) ([]byte, error) {
	return json.Marshal(map[string]string{"owner": r.nftOwner})
}

type testWasmService struct {
	wasmtypes.MsgServer
	reader *testContractReader
}

func (s testWasmService) MigrateContract(_ context.Context, msg *wasmtypes.MsgMigrateContract) (*wasmtypes.MsgMigrateContractResponse, error) {
	contract, err := address.NewBech32Codec(accountPrefix).StringToBytes(msg.Contract)
	if err != nil {
		return nil, err
	}
	s.reader.contracts[string(contract)] = msg.CodeID
	return &wasmtypes.MsgMigrateContractResponse{}, nil
}

func (testWasmService) ExecuteContract(context.Context, *wasmtypes.MsgExecuteContract) (*wasmtypes.MsgExecuteContractResponse, error) {
	return &wasmtypes.MsgExecuteContractResponse{}, nil
}

func TestWasmRechecksChecksumAtExecution(t *testing.T) {
	wallet := sdk.AccAddress(make([]byte, 20))
	contract := sdk.AccAddress(make([]byte, 32))
	ac := address.NewBech32Codec(accountPrefix)
	walletText, err := ac.BytesToString(wallet)
	require.NoError(t, err)
	contractText, err := ac.BytesToString(contract)
	require.NoError(t, err)
	var cubeChecksum []byte
	for _, group := range contractExitCases(walletText, walletText, walletText) {
		if group.name == "Cube" {
			cubeChecksum, err = hex.DecodeString(group.checksum)
			require.NoError(t, err)
		}
	}
	require.NotEmpty(t, cubeChecksum)
	reader := &testContractReader{
		contracts: map[string]uint64{string(contract): 1},
		checksums: map[uint64][]byte{1: cubeChecksum},
	}
	server := WasmServer{
		Policy: Ante{Config: &Config{
			params: params{ActivationHeight: 1, ExpiryTime: 101},
			listed: map[string]struct{}{string(wallet): {}},
		}},
		Reader: reader, MsgServer: testWasmService{},
	}
	ctx := sdk.Context{}.WithChainID(chainID).WithBlockHeight(2).WithBlockTime(time.Unix(100, 0))
	msg := &wasmtypes.MsgExecuteContract{
		Sender: walletText, Contract: contractText, Msg: wasmtypes.RawContractMessage(`{"withdraw_unstaked":{}}`),
	}
	require.NoError(t, server.check(ctx, msg))
	reader.contracts[string(contract)] = 2
	reader.checksums[2] = make([]byte, 32)
	_, err = server.ExecuteContract(ctx, msg)
	require.ErrorContains(t, err, "contract execute shape is restricted")
}
