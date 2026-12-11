package replay

import (
	"math/rand"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	appparams "github.com/babylonlabs-io/babylon/v4/app/params"
	"github.com/babylonlabs-io/babylon/v4/testutil/datagen"
	bstypes "github.com/babylonlabs-io/babylon/v4/x/btcstaking/types"
)

func checkTxReq(txBytes []byte) *abci.RequestCheckTx {
	return &abci.RequestCheckTx{Tx: txBytes, Type: abci.CheckTxType_New}
}

// newCreateFpMsg builds a MsgCreateFinalityProvider for addr that passes
// ValidateBasic, so that a rejection can only come from the missing route.
func newCreateFpMsg(t *testing.T, r *rand.Rand, addr sdk.AccAddress) *bstypes.MsgCreateFinalityProvider {
	sk, _, err := datagen.GenRandomBTCKeyPair(r)
	require.NoError(t, err)
	fp, err := datagen.GenCustomFinalityProvider(r, sk, addr)
	require.NoError(t, err)

	return &bstypes.MsgCreateFinalityProvider{
		Addr:        addr.String(),
		BtcPk:       fp.BtcPk,
		Pop:         fp.Pop,
		Commission:  bstypes.NewCommissionRates(*fp.Commission, fp.CommissionInfo.MaxRate, fp.CommissionInfo.MaxChangeRate),
		Description: fp.Description,
	}
}

// TestBlockedBtcStakingMsgsHaveNoRoute is the core invariant of the routeless
// design: the three disabled messages have no handler in the message service
// router, while every other x/btcstaking message keeps one.
func TestBlockedBtcStakingMsgsHaveNoRoute(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)

	router := d.App.MsgServiceRouter()

	blocked := []sdk.Msg{
		&bstypes.MsgCreateBTCDelegation{},
		&bstypes.MsgBtcStakeExpand{},
		&bstypes.MsgCreateFinalityProvider{},
	}
	for _, msg := range blocked {
		require.Nil(t, router.Handler(msg), "expected no route for %s", sdk.MsgTypeURL(msg))
	}

	stillRouted := []sdk.Msg{
		&bstypes.MsgEditFinalityProvider{},
		&bstypes.MsgAddBTCDelegationInclusionProof{},
		&bstypes.MsgAddCovenantSigs{},
		&bstypes.MsgBTCUndelegate{},
		&bstypes.MsgSelectiveSlashingEvidence{},
		&bstypes.MsgUpdateParams{},
	}
	for _, msg := range stillRouted {
		require.NotNil(t, router.Handler(msg), "expected a route for %s", sdk.MsgTypeURL(msg))
	}

	// the module is registered outside the module manager, so assert its query
	// service and not just its Msg service survived that move
	require.NotNil(t, d.App.GRPCQueryRouter().Route("/babylon.btcstaking.v1.Query/Params"), "lost the btcstaking query route")
}

// TestBlockedBtcStakingMsgRejectedInCheckTx shows a transaction carrying a
// disabled message never reaches a block. baseapp checks that every message of
// the transaction has a route before it runs the ante handler, and this one has
// none.
func TestBlockedBtcStakingMsgRejectedInCheckTx(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	msg := newCreateFpMsg(t, r, d.GetDriverAccountAddress())
	txBytes := d.CreateTx(t, d.SenderInfo, DefaultGasLimit, defaultFeeCoin, msg)

	res, err := d.App.CheckTx(checkTxReq(txBytes))
	require.NoError(t, err)
	require.NotEqual(t, uint32(0), res.Code, res.Log)
	require.Contains(t, res.Log, "no message handler found")
}

// TestBlockedBtcStakingMsgInsideAuthzExecFailsAtExecution: a disabled message
// nested in authz.MsgExec is not a message of the transaction, so the runTx
// route check does not see it and CheckTx accepts the transaction. x/authz then
// finds no route for it at execution, and the transaction pays its fee.
func TestBlockedBtcStakingMsgInsideAuthzExecFailsAtExecution(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	sender := d.GetDriverAccountAddress()
	msg := newCreateFpMsg(t, r, sender)
	exec := authz.NewMsgExec(sender, []sdk.Msg{msg})

	txBytes := d.CreateTx(t, d.SenderInfo, DefaultGasLimit, defaultFeeCoin, &exec)
	res, err := d.App.CheckTx(checkTxReq(txBytes))
	require.NoError(t, err)
	require.Equal(t, uint32(0), res.Code, res.Log)

	results := d.GenerateNewBlockAssertExecutionFailure()
	require.NotEmpty(t, results)
	require.Contains(t, results[0].Log, "unrecognized message route")
}

// TestBlockedBtcStakingMsgRejectedAtProposalSubmission shows x/gov refuses to
// create a proposal carrying a disabled message, because SubmitProposal checks
// the router for a route. The rejection lands when MsgSubmitProposal executes,
// not in CheckTx, because the disabled message is nested inside the proposal
// rather than being a message of the transaction.
func TestBlockedBtcStakingMsgRejectedAtProposalSubmission(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	d := NewBabylonAppDriverTmpDir(r, t)
	d.GenerateNewBlockAssertExecutionSuccess()

	prop := d.NewGovProp(newCreateFpMsg(t, r, appparams.AccGov))

	txBytes := d.CreateTx(t, d.SenderInfo, DefaultGasLimit, defaultFeeCoin, prop)
	res, err := d.App.CheckTx(checkTxReq(txBytes))
	require.NoError(t, err)
	require.Equal(t, uint32(0), res.Code, "the proposal tx itself is routable, so CheckTx accepts it")

	results := d.GenerateNewBlockAssertExecutionFailure()
	require.NotEmpty(t, results)
	require.Contains(t, results[0].Log, "proposal message not recognized by router")

	require.Empty(t, d.GovProposals(), "no proposal must be created")
}
