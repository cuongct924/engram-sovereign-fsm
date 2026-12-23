package sovereignty

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cuongct220020/engram-sovereign-fsm/x/anchor"
	"github.com/cuongct220020/engram-sovereign-fsm/x/da"
	"github.com/cuongct220020/engram-sovereign-fsm/x/sovereignty/keeper"
	"github.com/cuongct220020/engram-sovereign-fsm/x/sovereignty/types"
	"google.golang.org/protobuf/proto"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

const aggregatedHealthCertMarker = "ENGRAM_AGGREGATED_HEALTH_CERT_V1|"

// EncodeAggregatedHealthCertificate marshals the certificate (real protobuf,
// carries raw signature bytes) with a marker prefix, smuggled via Txs[0] --
// ProcessProposal gets no vote-extension payloads under ABCI 2.0.
func EncodeAggregatedHealthCertificate(c *types.AggregatedHealthCertificate) ([]byte, error) {
	body, err := proto.Marshal(c)
	if err != nil {
		return nil, err
	}
	return append([]byte(aggregatedHealthCertMarker), body...), nil
}

// DecodeAggregatedHealthCertificate returns ok=false (no error) if tx isn't
// a marker-prefixed certificate -- callers should treat that as "not
// present", not a decode failure.
func DecodeAggregatedHealthCertificate(tx []byte) (c *types.AggregatedHealthCertificate, ok bool, err error) {
	marker := []byte(aggregatedHealthCertMarker)
	if len(tx) < len(marker) || !bytes.Equal(tx[:len(marker)], marker) {
		return nil, false, nil
	}
	c = &types.AggregatedHealthCertificate{}
	if err := proto.Unmarshal(tx[len(marker):], c); err != nil {
		return nil, true, err
	}
	return c, true, nil
}

// fsmInputFromMetrics pairs committed counters with the caller-supplied
// metrics (FSMInit defaults, spec/core/EngramFSM.tla:195-220). metrics must
// be quorum-certified, never k.Metrics (this validator's own local sensor).
func fsmInputFromMetrics(ctx sdk.Context, k *keeper.Keeper, metrics *types.PeripheralMetrics) (currState string, in keeper.FSMInput) {
	currState, err := k.FSMState.Get(ctx)
	if err != nil {
		currState = types.StateAnchored
	}
	safeBlocks, _ := k.SafeBlocks.Get(ctx)
	suspiciousDuration, _ := k.SuspiciousDuration.Get(ctx)
	suspiciousSafeBlocks, _ := k.SuspiciousSafeBlocks.Get(ctx)
	unhealthyStreak, _ := k.UnhealthyStreak.Get(ctx)
	flapLevel, _ := k.FlapLevel.Get(ctx)
	proofValid, _ := k.ReanchoringProofValid.Get(ctx)
	recoveringEntryHeight, _ := k.RecoveringEntryHeight.Get(ctx)

	return currState, keeper.FSMInput{
		Metrics:               metrics,
		SafeBlocks:            safeBlocks,
		SuspiciousDuration:    suspiciousDuration,
		SuspiciousSafeBlocks:  suspiciousSafeBlocks,
		UnhealthyStreak:       unhealthyStreak,
		FlapLevel:             flapLevel,
		ReanchoringProofValid: proofValid,
		DABackfillValid:       keeper.DABackfillValid(metrics.DaContiguousHeight, recoveringEntryHeight),
	}
}

// voteExtensionsAvailableAt reports whether the extended commit of extHeight
// carries vote extensions (CometBFT's ABCIParams.VoteExtensionsEnabled). Only
// then can a proposer be held to a >=2f+1 certificate.
func voteExtensionsAvailableAt(ctx sdk.Context, extHeight int64) bool {
	cp := ctx.ConsensusParams()
	return cp.Abci != nil && cp.Abci.VoteExtensionsEnableHeight != 0 &&
		extHeight >= cp.Abci.VoteExtensionsEnableHeight
}

// degradedMetrics is the fail-safe aggregate when quorum can't be reached
// (chain start, before any vote extension exists): treat health as
// maximally degraded rather than assume healthy.
func degradedMetrics(params types.Params) *types.PeripheralMetrics {
	return &types.PeripheralMetrics{
		BtcGap: params.SovereignThreshold,
		DaGap:  params.DAThreshold,
	}
}

// byzantineFakeFSMStatePrefix / byzantineForgeBTCHash / byzantineFalseDA /
// byzantineCensorTxPrefix are ENGRAM_BYZANTINE_BEHAVIOR's recognized values
// (docs/EXPERIMENT.md's E8 A3/A4/A6/A7 rows); byzantine.go adds the f=2
// collusion hooks. Only the byzantine compose overrides ever set this env var.
const (
	byzantineFakeFSMStatePrefix = "fake_fsm_state:"
	byzantineForgeBTCHash       = "forge_btc_hash"
	byzantineFalseDA            = "false_da_attestation"
	byzantineCensorTxPrefix     = "censor_tx:"
)

// applyByzantineBehavior mutates cert's leader-claimed fields (and, for
// censor_tx, txs). Only the leader path calls this -- it can lie about its
// own claim, never rewrite what honest validators independently recompute.
func applyByzantineBehavior(behavior string, cert *types.AggregatedHealthCertificate, txs [][]byte) [][]byte {
	switch {
	case strings.HasPrefix(behavior, byzantineFakeFSMStatePrefix):
		// A6: claim a healthier state than the certified aggregate actually supports.
		cert.FsmState = strings.TrimPrefix(behavior, byzantineFakeFSMStatePrefix)
	case behavior == byzantineForgeBTCHash:
		// A4: claim the checkpoint advanced with a hash that doesn't match
		// ExpectedBlockHash -- every honest validator's check #3
		// (anchor.VerifyReceipt) must reject this independently.
		cert.BtcCheckpointBlockHashTag = "FORGED"
		cert.BtcCheckpointBlockHashHeight = cert.BtcCheckpointBlockHeight
	case behavior == byzantineFalseDA:
		// A3: claim DA attestation succeeded without a real submission backing it.
		cert.DaAttestation = true
		cert.DaPublishedBlockHeight++
	case behavior == byzantineStaleReceipt:
		// B6: authentic but old DA/BTC receipts (byzantine.go).
		applyByzantineStaleReceipt(cert)
	case behavior == byzantineIncludeWithdrawal:
		// B5: a withdrawal inside a block whose own claimed state locks
		// withdrawals; ProcessProposal's check #4 must reject it.
		if types.WithdrawLocked(cert.FsmState) {
			txs = append(txs, byzantineWithdrawalPayload(cert.Height+1))
		}
	case strings.HasPrefix(behavior, byzantineCensorTxPrefix):
		// A7: omit one specific tx despite it being in the mempool/
		// ForcedTxQueue, exercising IsCensoring against a real adversary.
		// Target is hex-encoded since raw bytes aren't guaranteed valid UTF-8
		// and don't survive Compose env/YAML interpolation unscathed.
		targetHex := strings.TrimPrefix(behavior, byzantineCensorTxPrefix)
		target, err := hex.DecodeString(targetHex)
		if err != nil {
			return txs
		}
		filtered := txs[:0:0]
		for _, tx := range txs {
			if bytes.Equal(tx, target) {
				continue
			}
			filtered = append(filtered, tx)
		}
		return filtered
	}
	return txs
}

// NewPrepareProposalHandler mirrors ServerInsertProposal
// (spec/core/EngramServer.tla:52-102). Never reads live sensors: aggregates
// the leader's own last-height precommit vote extensions
// (req.LocalLastCommit) into the same certified PeripheralMetrics every
// validator independently recomputes in ProcessProposal.
//
// The optional sensors are used only by the out-of-band hard-gated baseline,
// which reads the layers itself instead of aggregating a certificate.
func NewPrepareProposalHandler(k *keeper.Keeper, byzantineBehavior string, sensors ...*Sensors) sdk.PrepareProposalHandler {
	return func(ctx sdk.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
		certs := certificatesFromExtendedCommit(req.LocalLastCommit)
		if byzantineBehavior != "" {
			certs = applyByzantineCertificates(ctx, k, byzantineBehavior, certs)
		}
		extHeight := req.Height - 1
		metrics, ok := AggregateHealthCertificates(ctx, k, ctx.ChainID(), extHeight, certs)
		if k.Baseline.OutOfBand() {
			metrics, ok = liveMetrics(ctx, k, sensors)
		}
		if !ok {
			metrics = degradedMetrics(k.Params)
		}

		currState, in := fsmInputFromMetrics(ctx, k, metrics)
		targetState := keeper.CalculateNextState(currState, in, k.Params)
		if k.Baseline.HardGated() {
			targetState = types.StateAnchored
		}

		hEngramVerified, _ := k.HEngramVerified.Get(ctx)
		hBtcAnchored, _ := k.HBtcAnchored.Get(ctx)
		// hBtcCurrent: THIS round's certified median, not a committed keeper
		// read -- a committed value is always stale by one block, which
		// broke the cap below (froze h_btc_current at genesis forever).
		hBtcCurrent := metrics.BtcCurrentHeight
		// Advance h_btc_anchored via the certified median ConfirmedAnchorHeight,
		// capped at hBtcCurrent (checkpoint_block_height <= h_btc_current,
		// VerifyAnchorReceipt, EngramTendermint.tla:279-283).
		if metrics.ConfirmedAnchorHeight > hBtcAnchored && metrics.ConfirmedAnchorHeight <= hBtcCurrent {
			hBtcAnchored = metrics.ConfirmedAnchorHeight
		}
		// Preserve the start-of-round value for the zk_proof_ref freshness
		// check before applying the certified update below.
		hEngramVerifiedPrev := hEngramVerified
		if metrics.DaVerifiedHeight > hEngramVerified {
			hEngramVerified = metrics.DaVerifiedHeight
		}

		daReceipt := da.Receipt{
			PublishedBlockHeight: hEngramVerified,
			// Attestation represents historical retrievability (PublishedBlockHeight > 0).
			Attestation: hEngramVerified > 0,
		}
		btcReceipt := anchor.Receipt{
			CheckpointBlockHeight: hBtcAnchored,
			CheckpointBlockHash:   anchor.ExpectedBlockHash(hBtcAnchored),
		}

		healthy := types.IsHealthyCondition(in.Metrics, k.Params)
		// Attach zk_proof_ref (EngramServer.tla:73-76) once RECOVERING is
		// healthy, hysteresis is satisfied, and verification passes --
		// baseline via zkProofFreshnessBaseline, not a raw hEngramVerifiedPrev
		// read. Skip on absorbed degraded RECOVERING blocks (down-hysteresis).
		baseline := zkProofFreshnessBaseline(ctx, k, currState, hEngramVerifiedPrev)
		var zkProofRef []byte
		if targetState == types.StateRecovering && healthy && in.SafeBlocks == k.Params.RecoveryHysteresisWait &&
			daReceipt.Attestation && daReceipt.PublishedBlockHeight >= baseline {
			if root, rerr := k.LastAnchoredRoot.Get(ctx); rerr == nil {
				zkProofRef = root
			}
		}

		cert := &types.AggregatedHealthCertificate{
			Height:                       extHeight,
			Certificates:                 certs,
			FsmState:                     targetState,
			Healthy:                      healthy,
			Critical:                     types.IsCriticalCondition(in.Metrics, k.Params, in.SuspiciousDuration),
			DaPublishedBlockHeight:       daReceipt.PublishedBlockHeight,
			DaAttestation:                daReceipt.Attestation,
			BtcCheckpointBlockHeight:     btcReceipt.CheckpointBlockHeight,
			BtcCheckpointBlockHashTag:    btcReceipt.CheckpointBlockHash.Tag,
			BtcCheckpointBlockHashHeight: btcReceipt.CheckpointBlockHash.Height,
			ZkProofRef:                   zkProofRef,
		}

		innerTxs := req.Txs
		// Filter withdrawal transactions early to avoid proposing rejected TXs
		// and deadlocking rounds when withdrawals are locked (EngramTendermint.tla:332).
		if types.WithdrawLocked(targetState) && !k.Baseline.SkipsCircuitBreaker() &&
			!hasByzantineBehavior(splitByzantineBehaviors(byzantineBehavior), byzantineIncludeWithdrawal) {
			filtered := innerTxs[:0:0]
			for _, tx := range innerTxs {
				if containsWithdrawal(tx) {
					continue
				}
				filtered = append(filtered, tx)
			}
			innerTxs = filtered
		}
		for _, behavior := range splitByzantineBehaviors(byzantineBehavior) {
			innerTxs = applyByzantineBehavior(behavior, cert, innerTxs)
		}
		if byzantineBehavior != "" {
			// One line per proposal this node leads: E8's B9 sweep counts the
			// share of heights a Byzantine proposer controls from it.
			fmt.Printf("engramd: BYZANTINE PrepareProposal height=%d behavior=%s\n", req.Height, byzantineBehavior)
		}

		encoded, err := EncodeAggregatedHealthCertificate(cert)
		if err != nil {
			return nil, err
		}

		txs := make([][]byte, 0, len(innerTxs)+1)
		txs = append(txs, encoded)
		txs = append(txs, innerTxs...)
		return &abci.ResponsePrepareProposal{Txs: txs}, nil
	}
}

// verifyZkProofFlag ports VerifyZkProof (spec/core/EngramTendermint.tla:
// 265-268), using >= not the spec's strict >: ExtendVote never runs for a
// nil precommit, so after any round-skip a strict > against this round's
// own certificate-supplied value is unsatisfiable by construction (confirmed
// live: 48+ stuck nil-prevote rounds). >= still requires real attestation.
func verifyZkProofFlag(zkProofRef []byte, receipt da.Receipt, baseline uint64) bool {
	return len(zkProofRef) > 0 && receipt.Attestation && receipt.PublishedBlockHeight >= baseline
}

// zkProofFreshnessBaseline returns the freshness-check reference for
// zk_proof_ref (VerifyZkProof, EngramTendermint.tla:268): the snapshot from
// HEngramVerifiedAtRecoveryEntry once in RECOVERING, or the round's own
// pre-round value for the round that is itself entering RECOVERING.
func zkProofFreshnessBaseline(ctx sdk.Context, k *keeper.Keeper, currState string, hEngramVerifiedPrev uint64) uint64 {
	if currState != types.StateRecovering {
		return hEngramVerifiedPrev
	}
	baseline, err := k.HEngramVerifiedAtRecoveryEntry.Get(ctx)
	if err != nil {
		return hEngramVerifiedPrev
	}
	return baseline
}

// containsWithdrawal is a placeholder for ContainsWithdrawal
// (spec/core/EngramTendermint.tla:261), which treats tx values as an opaque
// enum with a distinguished TX_WITHDRAWAL member. Real Msg-based
// classification belongs to app/ante.go once a TxDecoder is wired here.
func containsWithdrawal(tx []byte) bool {
	return bytes.Contains(tx, []byte("TX_WITHDRAWAL"))
}

// NewProcessProposalHandler ports IsValidProposal (EngramTendermint.tla:
// 289-338) as a pure function of proposal bytes + committed state --
// AggregateHealthCertificates re-verifies Txs[0]'s certificate
// deterministically, closing an AppHash-divergence bug. Trade-off: a newly
// claimed BTC/DA checkpoint can only be spot-checked one block later (vote
// extensions lag proposals by a height); structural checks still gate
// proposal-time acceptance.
//
// The optional sensors are used only by the out-of-band hard-gated baseline.
func NewProcessProposalHandler(k *keeper.Keeper, sensors ...*Sensors) sdk.ProcessProposalHandler {
	reject := &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_REJECT}
	accept := &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT}

	return func(ctx sdk.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
		if len(req.Txs) == 0 {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=empty_txs\n", req.Height, req.Round)
			return reject, nil
		}
		ext, ok, err := DecodeAggregatedHealthCertificate(req.Txs[0])
		if err != nil || !ok {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=decode_cert err=%v ok=%v\n", req.Height, req.Round, err, ok)
			return reject, nil
		}
		if ext.Height != req.Height-1 {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=height_mismatch ext.Height=%d\n", req.Height, req.Round, ext.Height)
			return reject, nil
		}

		// 0. Censorship check (IsCensoring, EngramTendermint.tla:343-347). REJECT
		// yields a nil prevote (ABCI 2.0 can't force an immediate round advance).
		// MaxCensorshipRounds caps this so an uncommittable forced tx can't
		// reject every proposal forever.
		if uint64(req.Round) < k.Params.MaxCensorshipRounds {
			forcedTxQueue, err := k.ForcedTxQueueSlice(ctx)
			if err != nil {
				fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=forced_tx_queue_err err=%v\n", req.Height, req.Round, err)
				return reject, nil
			}
			if len(forcedTxQueue) > 0 {
				ignoredRounds := k.IgnoredRoundsMap(ctx, forcedTxQueue)
				included := make(map[string]bool, len(req.Txs)-1)
				for _, tx := range req.Txs[1:] {
					included[string(tx)] = true
				}
				if types.IsCensoring(forcedTxQueue, ignoredRounds, included, k.Params.MaxIgnoreRounds) {
					fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=censoring\n", req.Height, req.Round)
					return reject, nil
				}
			}
		}

		// Observations must come from the round that committed ext.Height,
		// by validators in that commit (certificatesBoundToCommit).
		if !k.Baseline.OutOfBand() && voteExtensionsAvailableAt(ctx, ext.Height) && !certificatesBoundToCommit(ext.Certificates, req.ProposedLastCommit) {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=certificate_not_bound_to_commit commitRound=%d certs=%d\n", req.Height, req.Round, req.ProposedLastCommit.Round, len(ext.Certificates))
			return reject, nil
		}

		// Recompute the SAME deterministic aggregation the leader claims to
		// have derived -- pure function over ext.Certificates, no live read.
		metrics, aggOk := AggregateHealthCertificates(ctx, k, ctx.ChainID(), ext.Height, ext.Certificates)
		if k.Baseline.OutOfBand() {
			metrics, aggOk = liveMetrics(ctx, k, sensors)
		}
		if !aggOk {
			// Once extensions exist, >=2f+1 is always available to an honest
			// proposer; accepting less would let one proposer omit observations
			// and force SOVEREIGN via the degraded fallback.
			if voteExtensionsAvailableAt(ctx, ext.Height) {
				fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=sub_quorum_certificate certs=%d\n", req.Height, req.Round, len(ext.Certificates))
				return reject, nil
			}
			metrics = degradedMetrics(k.Params)
		}
		currState, in := fsmInputFromMetrics(ctx, k, metrics)

		// 1. fsm_state cross-check (IsValidProposal:296).
		expectedState := keeper.CalculateNextState(currState, in, k.Params)
		if k.Baseline.HardGated() {
			expectedState = types.StateAnchored
		}
		if ext.FsmState != expectedState {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=fsm_state_mismatch ext=%s expected=%s currState=%s aggOk=%v safeBlocks=%d unhealthyStreak=%d susDur=%d susSafeBlocks=%d proofValid=%v\n",
				req.Height, req.Round, ext.FsmState, expectedState, currState, aggOk, in.SafeBlocks, in.UnhealthyStreak, in.SuspiciousDuration, in.SuspiciousSafeBlocks, in.ReanchoringProofValid)
			return reject, nil
		}

		// 1b. Healthy cross-check. Independent recomputation of health status
		// to safely validate ext.Healthy before CommitFSMTransition.
		// The out-of-band baseline compares against this validator's own live
		// read, which legitimately differs from the leader's, so the flags are
		// not cross-checked (the FSM is pinned to ANCHORED there anyway).
		if !k.Baseline.OutOfBand() && ext.Healthy != types.IsHealthyCondition(in.Metrics, k.Params) {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=healthy_mismatch ext.Healthy=%v computed=%v\n",
				req.Height, req.Round, ext.Healthy, types.IsHealthyCondition(in.Metrics, k.Params))
			return reject, nil
		}

		// 1c. Critical cross-check, same reason as 1b: CommitFSMTransition feeds
		// ext.Critical into flap_level, so it must be independently recomputed.
		if computed := types.IsCriticalCondition(in.Metrics, k.Params, in.SuspiciousDuration); !k.Baseline.OutOfBand() && ext.Critical != computed {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=critical_mismatch ext.Critical=%v computed=%v\n",
				req.Height, req.Round, ext.Critical, computed)
			return reject, nil
		}

		daReceipt := da.Receipt{PublishedBlockHeight: ext.DaPublishedBlockHeight, Attestation: ext.DaAttestation}
		btcReceipt := anchor.Receipt{
			CheckpointBlockHeight: ext.BtcCheckpointBlockHeight,
			CheckpointBlockHash:   anchor.BlockHash{Tag: ext.BtcCheckpointBlockHashTag, Height: ext.BtcCheckpointBlockHashHeight},
		}

		// Down-hysteresis absorption: when quorum already certifies a
		// non-critical unhealthy state (!ext.Healthy, !ext.Critical) and
		// CalculateNextState holds ANCHORED or RECOVERING only because
		// u+1 < EffectiveDownHysteresisThreshold, enforcing a fresh receipt
		// on the layer already certified unhealthy rejects every round and
		// prevents PreBlocker from incrementing u (deadlocking demotion).
		// Hard-gated baselines intentionally keep strict receipt enforcement,
		// and any layer still certified healthy keeps its receipt check.
		absorbingUnhealthy := !k.Baseline.HardGated() &&
			!ext.Healthy && !ext.Critical &&
			currState == ext.FsmState &&
			(ext.FsmState == types.StateAnchored || ext.FsmState == types.StateRecovering)

		// 2. DA pipeline check (IsValidProposal:308-311), utilizing req.Round
		// for round-based tolerance widening.
		round := uint64(req.Round)
		// h_engram_current is just req.Height -- trivially known, needs no
		// quorum certification. A committed k.HEngramCurrent read has the same
		// dead-write bug h_btc_current had (frozen at genesis, ExtendVote's
		// writes never stick), which round-skipped forever once
		// DaVerifiedHeight grew past 0.
		hEngramCurrent := uint64(req.Height)
		isDAHealthy := types.IsDAHealthy(in.Metrics, k.Params)
		daCheckState := ext.FsmState
		if absorbingUnhealthy && !isDAHealthy {
			daCheckState = types.StateSuspicious
		}
		if !da.VerifyReceipt(daReceipt, daCheckState, isDAHealthy, hEngramCurrent, k.Params.DAThreshold, round) {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=da_verify_receipt daReceipt=%+v fsmState=%s isDAHealthy=%v hEngramCurrent=%d daThreshold=%d\n",
				req.Height, req.Round, daReceipt, ext.FsmState, isDAHealthy, hEngramCurrent, k.Params.DAThreshold)
			return reject, nil
		}

		// 3. Settlement monotonicity & BTC check (IsValidProposal:327-329).
		// hBtcCurrent: this round's independently-recomputed certified median,
		// not a leader-claimed field or committed read -- see PrepareProposal's
		// matching comment for why a committed read is stale here.
		hBtcCurrent := in.Metrics.BtcCurrentHeight
		hBtcAnchored, _ := k.HBtcAnchored.Get(ctx)
		isBTCHealthy := types.IsBTCHealthy(in.Metrics, k.Params)
		btcCheckState := ext.FsmState
		if absorbingUnhealthy && !isBTCHealthy {
			btcCheckState = types.StateSuspicious
		}
		if !anchor.VerifyReceipt(btcReceipt, btcCheckState, isBTCHealthy, hBtcCurrent, hBtcAnchored, round, k.Params.KDeepFinality) {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=btc_verify_receipt btcReceipt=%+v fsmState=%s isBTCHealthy=%v hBtcCurrent=%d hBtcAnchored=%d kDeepFinality=%d\n",
				req.Height, req.Round, btcReceipt, ext.FsmState, isBTCHealthy, hBtcCurrent, hBtcAnchored, k.Params.KDeepFinality)
			return reject, nil
		}

		// 4. Circuit breaker: no withdrawal while SOVEREIGN/RECOVERING (IsValidProposal:332).
		if types.WithdrawLocked(ext.FsmState) && !k.Baseline.SkipsCircuitBreaker() {
			for _, tx := range req.Txs[1:] {
				if containsWithdrawal(tx) {
					fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=withdrawal_locked\n", req.Height, req.Round)
					return reject, nil
				}
			}
		}

		// 5. Re-anchoring ZK-proof gating (IsValidProposal:336-338). baseline
		// uses zkProofFreshnessBaseline, not a raw k.HEngramVerified read
		// (which ratchets every block and would starve this gate). Guarded on
		// ext.Healthy so an absorbed degraded RECOVERING block at SafeBlocks ==
		// RecoveryHysteresisWait is not forced to attach a fresh proof while
		// counting toward demotion back to SOVEREIGN.
		hEngramVerifiedCommitted, _ := k.HEngramVerified.Get(ctx)
		baseline := zkProofFreshnessBaseline(ctx, k, currState, hEngramVerifiedCommitted)
		if ext.FsmState == types.StateRecovering && ext.Healthy && in.SafeBlocks == k.Params.RecoveryHysteresisWait {
			if !verifyZkProofFlag(ext.ZkProofRef, daReceipt, baseline) {
				fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=zk_proof_gate zkProofRefLen=%d daReceipt=%+v baseline=%d\n",
					req.Height, req.Round, len(ext.ZkProofRef), daReceipt, baseline)
				return reject, nil
			}
		} else if len(ext.ZkProofRef) > 0 {
			fmt.Printf("engramd: ProcessProposal REJECT height=%d round=%d reason=unexpected_zk_proof_ref fsmState=%s safeBlocks=%d hysteresisWait=%d\n",
				req.Height, req.Round, ext.FsmState, in.SafeBlocks, k.Params.RecoveryHysteresisWait)
			return reject, nil
		}

		return accept, nil
	}
}

// liveMetrics is the out-of-band hard-gated baseline's observation: this
// validator's own sensor read at proposal time, with no certificate. It is
// deliberately non-deterministic across validators -- that is the cost of not
// routing the observation through the quorum.
func liveMetrics(ctx sdk.Context, k *keeper.Keeper, sensors []*Sensors) (*types.PeripheralMetrics, bool) {
	if len(sensors) == 0 || sensors[0] == nil {
		return nil, false
	}
	if err := RefreshMetrics(ctx, k, sensors[0]); err != nil {
		return nil, false
	}
	m, err := k.Metrics.Get(ctx)
	if err != nil {
		return nil, false
	}
	return m, true
}
