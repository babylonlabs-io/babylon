package keeper

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/store/prefix"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"

	bbn "github.com/babylonlabs-io/babylon/v5/types"
	"github.com/babylonlabs-io/babylon/v5/x/btcstaking/types"
	btcstktypes "github.com/babylonlabs-io/babylon/v5/x/btcstaking/types"
	ftypes "github.com/babylonlabs-io/babylon/v5/x/finality/types"
)

/* power distribution update */

// UpdatePowerDist updates the voting power table and distribution cache.
// This is triggered upon each `BeginBlock`
func (k Keeper) UpdatePowerDist(ctx context.Context) {
	sdcCtx := sdk.UnwrapSDKContext(ctx)
	height := uint64(sdcCtx.HeaderInfo().Height)
	btcTipHeight := k.BTCStakingKeeper.GetCurrentBTCHeight(ctx)

	// get the power dist cache in the last height
	dc := k.GetVotingPowerDistCache(ctx, height-1)
	if dc == nil {
		// no BTC staker at the prior height
		dc = ftypes.NewVotingPowerDistCache()
	}

	lastBTCTipHeight := k.BTCStakingKeeper.GetBTCHeightAtBabylonHeight(ctx, height-1)
	// clear all events that have been consumed in this function
	defer func() {
		for i := lastBTCTipHeight; i <= btcTipHeight; i++ {
			k.BTCStakingKeeper.ClearPowerDistUpdateEvents(ctx, i)
		}
	}()

	// The sunset does no power-distribution state work: its removal hooks would
	// walk every active FP, and x/incentive records every delegation under the
	// FP's address while x/costaking only counted those of active FPs, so a
	// costaker could go negative. It still drains external lifecycle events.
	if k.GetParams(ctx).MaxActiveFinalityProviders == 0 {
		if dc.Empty() {
			k.emitSunsetLifecycleEvents(sdcCtx, lastBTCTipHeight, btcTipHeight)
			return
		}
		// The sunset block still sees the pre-sunset cache: reconcile it once
		// to emit the terminal FP transitions, then drop the result in memory.
		newDc, state := k.ProcessAllPowerDistUpdateEvents(ctx, dc, lastBTCTipHeight, btcTipHeight)
		k.HandleFPStateUpdates(ctx, state, dc, newDc, false)
		return
	}

	// reconcile old voting power distribution cache and new events
	// to construct the new distribution
	newDc, state := k.ProcessAllPowerDistUpdateEvents(ctx, dc, lastBTCTipHeight, btcTipHeight)

	// record voting power and cache for this height
	k.RecordVotingPowerAndCache(ctx, newDc)

	// Execute the hooks logic based on the processed events and
	// currently updated voting power distribution cache.
	// It shuld first execute the hooks for BTC delegations and then for finality providers
	if err := k.processHooksBTCDelegation(sdcCtx, state, newDc); err != nil {
		panic(fmt.Errorf("failed to execute btc delegation hooks: %w", err))
	}

	// emit events for finality providers with state updates
	k.HandleFPStateUpdates(ctx, state, dc, newDc, true)
	// record metrics
	k.recordMetrics(newDc)
}

// emitSunsetLifecycleEvents emits queued events without reconstructing balances.
// After sunset no previous-block cache exists; subtracting expiring or unbonded
// stake from reconstructed zero balances would halt the block.
func (k Keeper) emitSunsetLifecycleEvents(ctx sdk.Context, lastBTCTipHeight, btcTipHeight uint32) {
	for btcHeight := lastBTCTipHeight; btcHeight <= btcTipHeight; btcHeight++ {
		iter := k.BTCStakingKeeper.PowerDistUpdateEventBtcHeightStoreIterator(ctx, btcHeight)
		for ; iter.Valid(); iter.Next() {
			var event btcstktypes.EventPowerDistUpdate
			k.cdc.MustUnmarshal(iter.Value(), &event)
			switch ev := event.Ev.(type) {
			case *types.EventPowerDistUpdate_BtcDelStateUpdate:
				if ev.BtcDelStateUpdate.NewState == types.BTCDelegationStatus_EXPIRED {
					btcDel, err := k.BTCStakingKeeper.GetBTCDelegation(ctx, ev.BtcDelStateUpdate.StakingTxHash)
					if err != nil {
						k.Logger(ctx).Error("failed to load BTC delegation for expiry event", "error", err, "staking_tx_hash", ev.BtcDelStateUpdate.StakingTxHash)
						continue
					}
					if btcDel.IsUnbondedEarly() {
						continue
					}
					types.EmitExpiredDelegationEvent(ctx, ev.BtcDelStateUpdate.StakingTxHash)
				}
			case *types.EventPowerDistUpdate_JailedFp:
				types.EmitJailedFPEvent(ctx, ev.JailedFp.Pk)
			case *types.EventPowerDistUpdate_SlashedFp:
				types.EmitSlashedFPEvent(ctx, ev.SlashedFp.Pk)
			}
		}
		iter.Close()
	}
}

// RecordVotingPowerAndCache assigns voting power to each active finality provider
// with the following consideration:
// 1. the fp must have timestamped pub rand
// 2. the fp must in the top x ranked by the voting power (x is given by maxActiveFps)
func (k Keeper) RecordVotingPowerAndCache(ctx context.Context, newDc *ftypes.VotingPowerDistCache) {
	if newDc == nil {
		panic("the voting power distribution cache cannot be nil")
	}

	babylonTipHeight := uint64(sdk.UnwrapSDKContext(ctx).HeaderInfo().Height)

	// label fps with whether it has timestamped pub rand so that these fps
	// will not be assigned voting power
	for _, fpDistInfo := range newDc.FinalityProviders {
		// TODO calling HasTimestampedPubRand potentially iterates
		// all the pub rand committed by the fpDistInfo, which might slow down
		// the process, need optimization
		fpDistInfo.IsTimestamped = k.HasTimestampedPubRand(ctx, fpDistInfo.BtcPk, babylonTipHeight)
	}

	// apply the finality provider voting power dist info to the new cache
	// after which the cache would have active fps that are top N fps ranked
	// by voting power with timestamped pub rand
	maxActiveFps := k.GetParams(ctx).MaxActiveFinalityProviders
	newDc.ApplyActiveFinalityProviders(maxActiveFps)

	// set voting power table for each active finality providers at this height
	for i := uint32(0); i < newDc.NumActiveFps; i++ {
		fp := newDc.FinalityProviders[i]
		k.SetVotingPower(ctx, fp.BtcPk.MustMarshal(), babylonTipHeight, fp.TotalBondedSat)
	}

	// set the voting power distribution cache of the current height
	k.SetVotingPowerDistCache(ctx, babylonTipHeight, newDc)
}

// HandleFPStateUpdates emits events and triggers hooks for finality providers with state updates
func (k Keeper) HandleFPStateUpdates(
	ctx context.Context,
	state *ftypes.ProcessingState,
	prevDc, newDc *ftypes.VotingPowerDistCache,
	shouldCallHooks bool,
) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)

	newlyActiveFPs := newDc.FindNewActiveFinalityProviders(prevDc)
	for _, fp := range newlyActiveFPs {
		k.processActiveFp(sdkCtx, fp, shouldCallHooks)
	}

	newlyInactiveFPs := newDc.FindNewInactiveFinalityProviders(prevDc)
	for _, fp := range newlyInactiveFPs {
		k.processInactiveFp(sdkCtx, state, fp, shouldCallHooks)
	}
}

// processActiveFp process newly active fps event emission and hooks call
func (k Keeper) processActiveFp(
	ctx sdk.Context,
	fp *ftypes.FinalityProviderDistInfo,
	shouldCallHooks bool,
) {
	if err := k.HandleActivatedFinalityProvider(ctx, fp.BtcPk); err != nil {
		panic(fmt.Errorf("failed to execute after finality provider %s activated", fp.BtcPk.MarshalHex()))
	}

	newState := types.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_ACTIVE
	statusChangeEvent := types.NewFinalityProviderStatusChangeEvent(fp.BtcPk, newState)
	if err := ctx.EventManager().EmitTypedEvent(statusChangeEvent); err != nil {
		panic(fmt.Errorf("failed to emit FinalityProviderStatusChangeEvent with status %s: %w", newState.String(), err))
	}

	fpBtcPkHex := fp.BtcPk.MarshalHex()
	k.Logger(ctx).Info("a new finality provider becomes active", "pk", fpBtcPkHex)
	if !shouldCallHooks {
		return
	}
	err := k.hooks.AfterBbnFpEntersActiveSet(ctx, fp.GetAddress())
	if err != nil {
		panic(fmt.Errorf("failed to call hook fp enters active set %s - %s: %w", fpBtcPkHex, fp.GetAddress().String(), err))
	}
}

// processInactiveFp process inactive fps event emission and hooks call
func (k Keeper) processInactiveFp(
	ctx sdk.Context,
	state *ftypes.ProcessingState,
	fp *ftypes.FinalityProviderDistInfo,
	shouldCallHooks bool,
) {
	if shouldCallHooks && state.IsFpInPrevActiveSet(fp.BtcPk) {
		fpAddr := fp.GetAddress()
		err := k.hooks.AfterBbnFpRemovedFromActiveSet(ctx, fpAddr)
		if err != nil {
			panic(fmt.Errorf("failed to call hook fp removed from active set %s - %s: %w", fp.BtcPk.MarshalHex(), fpAddr.String(), err))
		}
	}

	if isFpSlashedOrJailed(state, fp) {
		// if it is jailed or slashed the event was already emitted
		return
	}
	newStatus := types.FinalityProviderStatus_FINALITY_PROVIDER_STATUS_INACTIVE
	statusChangeEvent := types.NewFinalityProviderStatusChangeEvent(fp.BtcPk, newStatus)
	if err := ctx.EventManager().EmitTypedEvent(statusChangeEvent); err != nil {
		panic(fmt.Errorf("failed to emit FinalityProviderStatusChangeEvent with status %s: %w", newStatus.String(), err))
	}
	k.Logger(ctx).Info("a new finality provider becomes inactive", "pk", fp.BtcPk.MarshalHex())
}

func isFpSlashedOrJailed(state *ftypes.ProcessingState, fp *ftypes.FinalityProviderDistInfo) bool {
	if fp.IsJailed || fp.IsSlashed {
		return true
	}

	fpBtcPkHex := fp.BtcPk.MarshalHex()
	fpstate := state.FPStatesByBtcPk[fpBtcPkHex]
	return fpstate == ftypes.FinalityProviderState_JAILED || fpstate == ftypes.FinalityProviderState_SLASHED
}

// HandleActivatedFinalityProvider updates the signing info start height or create a new signing info
func (k Keeper) HandleActivatedFinalityProvider(ctx context.Context, fpPk *bbn.BIP340PubKey) error {
	signingInfo, err := k.FinalityProviderSigningTracker.Get(ctx, fpPk.MustMarshal())
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if err == nil {
		// reset signing info
		signingInfo.StartHeight = sdkCtx.HeaderInfo().Height
		signingInfo.JailedUntil = time.Unix(0, 0).UTC()
	} else if errors.Is(err, collections.ErrNotFound) {
		signingInfo = ftypes.NewFinalityProviderSigningInfo(
			fpPk,
			sdkCtx.BlockHeight(),
			0,
		)
	}

	return k.FinalityProviderSigningTracker.Set(ctx, fpPk.MustMarshal(), signingInfo)
}

func (k Keeper) recordMetrics(dc *ftypes.VotingPowerDistCache) {
	// number of active FPs
	numActiveFPs := int(dc.NumActiveFps)
	types.RecordActiveFinalityProviders(numActiveFPs)
	// number of inactive FPs
	numInactiveFPs := len(dc.FinalityProviders) - numActiveFPs
	types.RecordInactiveFinalityProviders(numInactiveFPs)
	// staked Satoshi
	stakedSats := btcutil.Amount(0)
	for _, fp := range dc.FinalityProviders {
		stakedSats += btcutil.Amount(fp.TotalBondedSat)
	}
	numStakedBTCs := stakedSats.ToBTC()
	types.RecordMetricsKeyStakedBitcoins(float32(numStakedBTCs))
	// TODO: record number of BTC delegations under different status
}

// ProcessAllPowerDistUpdateEvents processes all events that affect
// voting power distribution and returns a new distribution cache.
// The following events will affect the voting power distribution:
// - newly active BTC delegations
// - newly unbonded BTC delegations
// - slashed finality providers
// - newly jailed finality providers
// - newly unjailed finality providers
func (k Keeper) ProcessAllPowerDistUpdateEvents(
	ctx context.Context,
	dc *ftypes.VotingPowerDistCache,
	lastBTCTip uint32,
	curBTCTip uint32,
) (*ftypes.VotingPowerDistCache, *ftypes.ProcessingState) {
	state := ftypes.NewProcessingState()
	sdkCtx := sdk.UnwrapSDKContext(ctx)

	// Populates state.PrevFpStatusByBtcPk before processing events
	state.FillByPrevVpDstCache(dc)
	for btcHeight := lastBTCTip; btcHeight <= curBTCTip; btcHeight++ {
		k.processEventsAtHeight(sdkCtx, btcHeight, state)
	}

	// Process events for terminal states (EXPIRED btc delegations and SLASHED finality providers)
	k.processExpiredEvents(ctx, sdkCtx, state)
	processSlashedEvents(sdkCtx, state)

	/*
		At this point, there is voting power update.
		Then, construct a voting power dist cache by reconciling the previous
		cache and all the new events.
	*/
	// TODO: the algorithm needs to iterate over all the finality providers so remains
	// sub-optimal. Ideally we only need to iterate over all events above rather
	// than the entire cache.
	newDc := ftypes.NewVotingPowerDistCache()

	// iterate over all finality providers and apply all events
	for i := range dc.FinalityProviders {
		// create a copy of the finality provider
		fp := *dc.FinalityProviders[i]
		fpBTCPKHex := fp.BtcPk.MarshalHex()

		switch state.FPStatesByBtcPk[fpBTCPKHex] {
		case ftypes.FinalityProviderState_SLASHED:
			// if this finality provider is slashed, continue to avoid
			// assigning delegation to it
			fp.IsSlashed = true
			continue
		case ftypes.FinalityProviderState_JAILED:
			// set IsJailed to be true if the fp is jailed
			// Note that jailed fp can still accept delegations
			// but won't be assigned with voting power
			fp.IsJailed = true
		case ftypes.FinalityProviderState_UNJAILED:
			// set IsJailed to be false if the fp is unjailed
			fp.IsJailed = false
		}

		// process all delta in delegated satoshis under this finality provider
		fpDeltaSats := state.DeltaSatsByFpBtcPk[fpBTCPKHex]
		// handle delta sats based on new BTC delegations and
		// unbonded delegations for this finality provider
		if err := fp.ChangeDeltaSats(fpDeltaSats); err != nil {
			panic(fmt.Sprintf("unable to update delta sats %d fp %s - %s", fpDeltaSats, fpBTCPKHex, err.Error()))
		}
		// remove the finality provider entry in fpActiveSats map, so that
		// after the for loop the rest entries in fpActiveSats belongs to new
		// finality providers with new BTC delegations
		delete(state.DeltaSatsByFpBtcPk, fpBTCPKHex)

		// add this finality provider to the new cache if it has voting power
		if fp.TotalBondedSat > 0 {
			newDc.AddFinalityProviderDistInfo(&fp)
		}
	}

	/*
		process new BTC delegations under new finality providers in activeBTCDels
	*/
	// sort new finality providers in activeBTCDels to ensure determinism
	fpActiveBtcPkHexList := make([]string, 0, len(state.DeltaSatsByFpBtcPk))
	for fpBTCPKHex := range state.DeltaSatsByFpBtcPk {
		// if the fp was slashed, should not even be added to the list
		if state.FPStatesByBtcPk[fpBTCPKHex] == ftypes.FinalityProviderState_SLASHED {
			continue
		}
		fpActiveBtcPkHexList = append(fpActiveBtcPkHexList, fpBTCPKHex)
	}
	sort.SliceStable(fpActiveBtcPkHexList, func(i, j int) bool {
		return fpActiveBtcPkHexList[i] < fpActiveBtcPkHexList[j]
	})

	// for each new finality provider, apply the new BTC delegations to the new dist cache
	for _, fpBTCPKHex := range fpActiveBtcPkHexList {
		// get the finality provider and initialise its dist info
		newFP, err := k.loadFP(ctx, state.FpByBtcPk, fpBTCPKHex)
		if err != nil {
			panic(fmt.Sprintf("unable to load fp %s - %s", fpBTCPKHex, err.Error()))
		}
		// if the fp is slashed it shouldn't be included in the newDc
		if newFP.IsSlashed() {
			// case if a BTC delegation is created without inclusion proof
			// the finality provider gets slashed
			// inclusion proof gets included and generates an EventPowerDistUpdate_BtcDelStateUpdate
			continue
		}
		fpDistInfo := ftypes.NewFinalityProviderDistInfo(newFP)

		// check for jailing cases
		switch state.FPStatesByBtcPk[fpBTCPKHex] {
		case ftypes.FinalityProviderState_JAILED:
			fpDistInfo.IsJailed = true
		case ftypes.FinalityProviderState_UNJAILED:
			fpDistInfo.IsJailed = false
		}

		// update the bonded sats for this finality provider
		// if had any delta sats during the power distribution change
		fpDeltaSats := state.DeltaSatsByFpBtcPk[fpBTCPKHex]
		if err := fpDistInfo.ChangeDeltaSats(fpDeltaSats); err != nil {
			panic(fmt.Sprintf("unable to update delta sats %d fp %s - %s", fpDeltaSats, fpBTCPKHex, err.Error()))
		}

		// add this finality provider to the new cache if it has voting power
		if fpDistInfo.TotalBondedSat > 0 {
			newDc.AddFinalityProviderDistInfo(fpDistInfo)
		}
	}

	return newDc, state
}

// processEventsAtHeight processes all power distribution update events at a given BTC height
// and updates the processing state accordingly.
// It iterates through the events, classifying them into BTC delegation updates and finality provider
// state updates. It handles BTC delegation updates immediately, while deferring expired events
// for later processing. Finality provider state updates are processed immediately.
func (k Keeper) processEventsAtHeight(
	ctx sdk.Context,
	btcHeight uint32,
	state *ftypes.ProcessingState,
) {
	iter := k.BTCStakingKeeper.PowerDistUpdateEventBtcHeightStoreIterator(ctx, btcHeight)
	defer iter.Close()

	for ; iter.Valid(); iter.Next() {
		var event btcstktypes.EventPowerDistUpdate
		k.cdc.MustUnmarshal(iter.Value(), &event)

		switch typedEvent := event.Ev.(type) {
		case *types.EventPowerDistUpdate_BtcDelStateUpdate:
			if typedEvent.BtcDelStateUpdate.NewState == types.BTCDelegationStatus_EXPIRED {
				// Defer EXPIRED events for later processing
				state.ExpiredEvents = append(state.ExpiredEvents, typedEvent)
			} else {
				// Process ACTIVE/UNBONDED events immediately
				k.processBtcDelUpdate(ctx, state, typedEvent)
			}
		case *types.EventPowerDistUpdate_SlashedFp:
			// Defer SLASHED events for later processing
			state.SlashedEvents = append(state.SlashedEvents, typedEvent)
		default:
			// Process all other FP events immediately
			processFPEventImmediate(ctx, state, event)
		}
	}
}

// processBtcDelUpdate processes a BTC delegation update event immediately.
// It handles the BTC delegation state update by checking the new state and
// updating the processing state accordingly.
func (k Keeper) processBtcDelUpdate(ctx context.Context, state *ftypes.ProcessingState, event *types.EventPowerDistUpdate_BtcDelStateUpdate) {
	delEvent := event.BtcDelStateUpdate
	delStkTxHash := delEvent.StakingTxHash

	btcDel, err := k.BTCStakingKeeper.GetBTCDelegation(ctx, delStkTxHash)
	if err != nil {
		panic(err) // only programming error
	}
	delParams := k.BTCStakingKeeper.GetParamsByVersion(ctx, btcDel.ParamsVersion)

	switch delEvent.NewState {
	case types.BTCDelegationStatus_ACTIVE:
		k.processPowerDistUpdateEventActive(state, btcDel)
	case types.BTCDelegationStatus_UNBONDED:
		// In case of delegation transtioning from phase-1 it is possible that
		// somebody unbonds before receiving the required covenant signatures.
		hasQuorum, err := k.BTCStakingKeeper.BtcDelHasCovenantQuorums(ctx, btcDel, delParams.CovenantQuorum)
		if err != nil {
			panic(err)
		}
		if hasQuorum {
			// add the unbonded BTC delegation to the map
			k.processPowerDistUpdateEventUnbond(state, btcDel)
		}
	}
}

func processFPEventImmediate(ctx sdk.Context, state *ftypes.ProcessingState, event types.EventPowerDistUpdate) {
	switch typedEvent := event.Ev.(type) {
	case *types.EventPowerDistUpdate_JailedFp:
		// record jailed fps
		types.EmitJailedFPEvent(ctx, typedEvent.JailedFp.Pk)
		state.FPStatesByBtcPk[typedEvent.JailedFp.Pk.MarshalHex()] = ftypes.FinalityProviderState_JAILED
	case *types.EventPowerDistUpdate_UnjailedFp:
		// record unjailed fps
		state.FPStatesByBtcPk[typedEvent.UnjailedFp.Pk.MarshalHex()] = ftypes.FinalityProviderState_UNJAILED
	}
}

func (k Keeper) processExpiredEvents(ctx context.Context, sdkCtx sdk.Context, state *ftypes.ProcessingState) {
	for _, event := range state.ExpiredEvents {
		delEvent := event.BtcDelStateUpdate
		delStkTxHash := delEvent.StakingTxHash

		btcDel, err := k.BTCStakingKeeper.GetBTCDelegation(ctx, delStkTxHash)
		if err != nil {
			panic(err) // only programming error
		}

		if btcDel.IsUnbondedEarly() {
			continue
		}
		types.EmitExpiredDelegationEvent(sdkCtx, delStkTxHash)
		delParams := k.BTCStakingKeeper.GetParamsByVersion(ctx, btcDel.ParamsVersion)

		// We process expired event if:
		// - it hasn't unbonded early
		// - it has all required covenant signatures
		hasQuorum, err := k.BTCStakingKeeper.BtcDelHasCovenantQuorums(ctx, btcDel, delParams.CovenantQuorum)
		if err != nil {
			panic(err)
		}
		if hasQuorum {
			// only adds to the new unbonded list if it hasn't
			// previously unbonded with types.BTCDelegationStatus_UNBONDED
			k.processPowerDistUpdateEventUnbond(state, btcDel)
		}
	}
}

func processSlashedEvents(ctx sdk.Context, state *ftypes.ProcessingState) {
	for _, event := range state.SlashedEvents {
		// record slashed fps
		types.EmitSlashedFPEvent(ctx, event.SlashedFp.Pk)
		fpBTCPKHex := event.SlashedFp.Pk.MarshalHex()
		state.FPStatesByBtcPk[fpBTCPKHex] = ftypes.FinalityProviderState_SLASHED
		// TODO(rafilx): handle slashed fps prunning
		// It is not possible to slash fp and delete all of his data at the
		// babylon block height that is being processed, because
		// the function RewardBTCStaking is called a few blocks behind.
		// If the data is deleted at the slash event, when slashed fps are
		// receiving rewards from a few blocks behind HandleRewarding
		// verifies the next block height to be rewarded.
	}
}

// processPowerDistUpdateEventUnbond actively updates the unbonded sats
// map and process the incentives reward tracking structures for unbonded btc dels.
func (k Keeper) processPowerDistUpdateEventUnbond(
	state *ftypes.ProcessingState,
	btcDel *types.BTCDelegation,
) {
	for _, fpBTCPK := range btcDel.FpBtcPkList {
		fpBTCPKHex := fpBTCPK.MarshalHex()
		state.AddUnbondingDelegation(btcDel.StakerAddr, fpBTCPK, btcDel.TotalSat)
		state.DeltaSatsByFpBtcPk[fpBTCPKHex] -= int64(btcDel.TotalSat)
	}
}

// processPowerDistUpdateEventActive actively handles the activated sats
// map and process the incentives reward tracking structures for activated btc dels.
func (k Keeper) processPowerDistUpdateEventActive(
	state *ftypes.ProcessingState,
	btcDel *types.BTCDelegation,
) {
	// newly active BTC delegation
	// add the BTC delegation to each multi-staked finality provider
	for _, fpBTCPK := range btcDel.FpBtcPkList {
		fpBTCPKHex := fpBTCPK.MarshalHex()
		state.AddActiveDelegation(btcDel.StakerAddr, fpBTCPK, btcDel.TotalSat)
		state.DeltaSatsByFpBtcPk[fpBTCPKHex] += int64(btcDel.TotalSat)
	}
}

func (k Keeper) SetVotingPowerDistCache(ctx context.Context, height uint64, dc *ftypes.VotingPowerDistCache) {
	store := k.votingPowerDistCacheStore(ctx)
	store.Set(sdk.Uint64ToBigEndian(height), k.cdc.MustMarshal(dc))
}

func (k Keeper) GetVotingPowerDistCache(ctx context.Context, height uint64) *ftypes.VotingPowerDistCache {
	store := k.votingPowerDistCacheStore(ctx)
	rdcBytes := store.Get(sdk.Uint64ToBigEndian(height))
	if len(rdcBytes) == 0 {
		return nil
	}
	var dc ftypes.VotingPowerDistCache
	k.cdc.MustUnmarshal(rdcBytes, &dc)
	return &dc
}

func (k Keeper) RemoveVotingPowerDistCache(ctx context.Context, height uint64) {
	store := k.votingPowerDistCacheStore(ctx)
	store.Delete(sdk.Uint64ToBigEndian(height))
}

// votingPowerDistCacheStore returns the KVStore of the voting power distribution cache
// prefix: VotingPowerDistCacheKey
// key: Babylon block height
// value: VotingPowerDistCache
func (k Keeper) votingPowerDistCacheStore(ctx context.Context) prefix.Store {
	storeAdapter := runtime.KVStoreAdapter(k.storeService.OpenKVStore(ctx))
	return prefix.NewStore(storeAdapter, ftypes.VotingPowerDistCacheKey)
}

// processBtcDelHook executes the given hook function for each BTC delegation
func (k Keeper) processBtcDelHook(
	ctx sdk.Context,
	state *ftypes.ProcessingState,
	fpDels []ftypes.DelegationInfo,
	activeFpsByBtcPkInCurrSet map[string]struct{},
	hookFn func(
		ctx context.Context,
		fpAddr, btcDelAddr sdk.AccAddress,
		isFpActiveInPrevSet, isFpActiveInCurrSet bool,
		sats uint64,
	) error) error {
	// execute hooks for newly active BTC delegations
	for _, del := range fpDels {
		fp, err := k.loadFP(ctx, state.FpByBtcPk, del.FpBtcPk)
		if err != nil {
			k.Logger(ctx).Error(
				"failed to execute hooks for the given fp",
				err,
				"fp_btc_pk", del.FpBtcPk,
			)
			return fmt.Errorf("failed to load fp %s: %w", del.FpBtcPk, err)
		}

		_, isFpInCurrActiveSet := activeFpsByBtcPkInCurrSet[fp.BtcPk.MarshalHex()]
		err = hookFn(
			ctx, fp.Address(),
			del.Delegator,
			state.IsFpInPrevActiveSet(fp.BtcPk),
			isFpInCurrActiveSet,
			del.TotalSat,
		)
		if err != nil {
			k.Logger(ctx).Error(
				"hook failed", err,
				"fp_btc_pk", del.FpBtcPk,
			)
			return fmt.Errorf("failed to call hook for fp %s: %w", del.FpBtcPk, err)
		}
	}
	return nil
}

func (k Keeper) processActiveBtcDelHook(
	ctx sdk.Context,
	state *ftypes.ProcessingState,
	activeFpsByBtcPk map[string]struct{},
) error {
	return k.processBtcDelHook(ctx, state, state.ActiveDelegations, activeFpsByBtcPk, k.hooks.AfterBtcDelegationActivated)
}

func (k Keeper) processUnbondingBtcDelHook(
	ctx sdk.Context,
	state *ftypes.ProcessingState,
	activeFpsByBtcPk map[string]struct{},
) error {
	return k.processBtcDelHook(ctx, state, state.UnbondingDelegations, activeFpsByBtcPk, k.hooks.AfterBtcDelegationUnbonded)
}

// processHooksBTCDelegation calls all the changes of btc delegation activation and unbonding/withdraw
// it needs to call all the actives first to avoid reaching negative values of sats.
func (k Keeper) processHooksBTCDelegation(ctx sdk.Context, state *ftypes.ProcessingState, newDc *ftypes.VotingPowerDistCache) error {
	activeFpsByBtcPk := newDc.ActiveFpsByBtcPk()
	if err := k.processActiveBtcDelHook(ctx, state, activeFpsByBtcPk); err != nil {
		return fmt.Errorf("failed to execute active btc delegation hooks: %w", err)
	}
	if err := k.processUnbondingBtcDelHook(ctx, state, activeFpsByBtcPk); err != nil {
		return fmt.Errorf("failed to execute unbonding btc delegation hooks: %w", err)
	}
	return nil
}

func (k Keeper) loadFP(
	ctx context.Context,
	cacheFpByBtcPkHex map[string]*types.FinalityProvider,
	fpBTCPKHex string,
) (*types.FinalityProvider, error) {
	fp, found := cacheFpByBtcPkHex[fpBTCPKHex]
	if !found {
		fpBTCPK, err := bbn.NewBIP340PubKeyFromHex(fpBTCPKHex)
		if err != nil {
			return nil, err
		}
		fp, err = k.BTCStakingKeeper.GetFinalityProvider(ctx, *fpBTCPK)
		if err != nil {
			return nil, err
		}
		cacheFpByBtcPkHex[fpBTCPKHex] = fp
	}

	return fp, nil
}
