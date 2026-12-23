package sovereignty_test

import (
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cuongct220020/engram-sovereign-fsm/x/sovereignty"
	"github.com/cuongct220020/engram-sovereign-fsm/x/sovereignty/keeper"
	"github.com/cuongct220020/engram-sovereign-fsm/x/sovereignty/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// extendedCommitOf signs metrics as all validators in vals for (extHeight, round)
// and returns both ExtendedCommitInfo (for PrepareProposal) and CommitInfo (for
// ProcessProposal).
func extendedCommitOf(
	t *testing.T,
	vals []testValidator,
	extHeight int64,
	round int32,
	metrics *types.PeripheralMetrics,
) (abci.ExtendedCommitInfo, abci.CommitInfo) {
	t.Helper()
	certs := signCertificatesAtRound(t, vals, testChainID, extHeight, round, metrics)
	extVotes := make([]abci.ExtendedVoteInfo, len(certs))
	commitVotes := make([]abci.VoteInfo, len(certs))
	for i, c := range certs {
		v := abci.Validator{Address: c.ValidatorAddress, Power: 1}
		extVotes[i] = abci.ExtendedVoteInfo{
			Validator:          v,
			VoteExtension:      c.MetricsExtension,
			ExtensionSignature: c.ExtensionSignature,
			BlockIdFlag:        cmtproto.BlockIDFlagCommit,
		}
		commitVotes[i] = abci.VoteInfo{
			Validator:   v,
			BlockIdFlag: cmtproto.BlockIDFlagCommit,
		}
	}
	return abci.ExtendedCommitInfo{Round: round, Votes: extVotes},
		abci.CommitInfo{Round: round, Votes: commitVotes}
}

// runBoundaryHeight executes PrepareProposal -> ProcessProposal (trying rounds
// 0..maxRounds-1 until accepted) -> PreBlocker (FinalizeBlock) at height h.
// Returns (accepted, acceptedRound, rejectedRounds, committedState, committedStreak).
func runBoundaryHeight(
	t *testing.T,
	k *keeper.Keeper,
	ctx sdk.Context,
	vals []testValidator,
	height int64,
	metrics *types.PeripheralMetrics,
	maxRounds int32,
	extraTxs ...[]byte,
) (bool, int32, int, string, uint64) {
	t.Helper()
	hCtx := ctx.WithBlockHeight(height)
	extCommit, lastCommit := extendedCommitOf(t, vals, height-1, 0, metrics)

	prepResp, err := sovereignty.NewPrepareProposalHandler(k, "")(hCtx, &abci.RequestPrepareProposal{
		Height:          height,
		Txs:             extraTxs,
		LocalLastCommit: extCommit,
	})
	require.NoError(t, err)

	proc := sovereignty.NewProcessProposalHandler(k)
	rejected := 0
	for r := int32(0); r < maxRounds; r++ {
		procResp, err := proc(hCtx, &abci.RequestProcessProposal{
			Height:             height,
			Round:              r,
			Txs:                prepResp.Txs,
			ProposedLastCommit: lastCommit,
		})
		require.NoError(t, err)
		if procResp.IsAccepted() {
			_, err = sovereignty.NewPreBlocker(k)(hCtx, &abci.RequestFinalizeBlock{
				Height: height,
				Txs:    prepResp.Txs,
				Hash:   []byte{byte(height)},
			})
			require.NoError(t, err)
			st, _ := k.FSMState.Get(hCtx)
			u, _ := k.UnhealthyStreak.Get(hCtx)
			return true, r, rejected, st, u
		}
		rejected++
	}
	st, _ := k.FSMState.Get(hCtx)
	u, _ := k.UnhealthyStreak.Get(hCtx)
	return false, -1, rejected, st, u
}

func healthyBaseMetrics(p types.Params, btcHeight, anchorHeight, daVerified uint64) *types.PeripheralMetrics {
	return &types.PeripheralMetrics{
		BtcGap:                btcHeight - anchorHeight,
		DaGap:                 0,
		SubnetDiversity:       p.MinSubnetDiversity,
		ActiveAnchors:         p.MinAnchorPeers,
		CleanPeers:            p.MinPeers,
		AvgPeerTenure:         p.MinAvgTenure,
		PeerLatency:           10,
		ConfirmedAnchorHeight: anchorHeight,
		BtcCurrentHeight:      btcHeight,
		DaVerifiedHeight:      daVerified,
		DaContiguousHeight:    daVerified,
	}
}

// TestHysteresisBoundary_AnchoredHardDAOutageAtReceiptExpiration exercises a
// sudden DA hard outage right at the receipt-expiration boundary
// (L_0 = DA_THRESHOLD + 5 = 35 > DA_THRESHOLD + Tolerance(r>=3) = 34) with
// k_down = 2 and initial UnhealthyStreak u = 0.
//
// Without down-hysteresis receipt relaxation, block h stays in ANCHORED while
// da.VerifyReceipt rejects every round r >= 0, so PreBlocker never increments u
// and the chain stalls indefinitely. With the hardening fix, block h commits
// at round 0 (u: 0 -> 1) and block h+1 demotes ANCHORED -> SUSPICIOUS.
func TestHysteresisBoundary_AnchoredHardDAOutageAtReceiptExpiration(t *testing.T) {
	k, ctx := newTestKeeperCtx(t)
	ctx = withVoteExtensionsEnabledAt(ctx, 1)
	vals := newTestValidators(t, k, ctx, 4)

	p := k.Params
	require.Equal(t, uint64(2), p.DownHysteresisThreshold)
	require.Equal(t, uint64(30), p.DAThreshold)

	// Start in ANCHORED at height 100 with last verified DA receipt at height 65
	// (lag = 35 > DA_THRESHOLD + max tolerance = 34) and u = 0.
	const lastDAHeight = uint64(65)
	const startHeight = int64(100)
	require.NoError(t, k.FSMState.Set(ctx, types.StateAnchored))
	require.NoError(t, k.UnhealthyStreak.Set(ctx, 0))
	require.NoError(t, k.HEngramVerified.Set(ctx, lastDAHeight))
	require.NoError(t, k.HBtcAnchored.Set(ctx, 20))

	// Quorum certifies DA hard outage (da_gap = 35 >= 30, DAS + attestation failed),
	// while BTC and P2P remain healthy (warning, not critical).
	m0 := healthyBaseMetrics(p, 22, 20, lastDAHeight)
	m0.DaGap = uint64(startHeight) - lastDAHeight
	m0.IsDasFailed = true
	m0.IsAttestationFailed = true

	accepted, round, rejected, state, u := runBoundaryHeight(t, k, ctx, vals, startHeight, m0, 6)
	t.Logf("ANCHORED boundary h=%d: accepted=%v round=%d rejectedRounds=%d nextState=%s u=%d",
		startHeight, accepted, round, rejected, state, u)
	require.True(t, accepted, "block h must commit under down-hysteresis absorption instead of deadlocking")
	require.Equal(t, int32(0), round)
	require.Equal(t, 0, rejected)
	require.Equal(t, types.StateAnchored, state)
	require.Equal(t, uint64(1), u)

	// Height h+1: u+1 = 2 >= k_down = 2 -> demotes to SUSPICIOUS.
	m1 := healthyBaseMetrics(p, 22, 20, lastDAHeight)
	m1.DaGap = uint64(startHeight+1) - lastDAHeight
	m1.IsDasFailed = true
	m1.IsAttestationFailed = true

	accepted, round, rejected, state, u = runBoundaryHeight(t, k, ctx, vals, startHeight+1, m1, 6)
	t.Logf("ANCHORED boundary h=%d: accepted=%v round=%d rejectedRounds=%d nextState=%s u=%d",
		startHeight+1, accepted, round, rejected, state, u)
	require.True(t, accepted)
	require.Equal(t, int32(0), round)
	require.Equal(t, types.StateSuspicious, state)
	require.Equal(t, uint64(0), u)
}

// TestHysteresisBoundary_RecoveringHardDAOutageReDegradesToSovereign verifies
// the symmetric boundary case in RECOVERING (including with SafeBlocks already
// at RecoveryHysteresisWait): DA failure right at receipt expiration with
// k_down = 2, u = 0 must absorb block h (keeping withdrawals locked, u: 0->1)
// and demote RECOVERING -> SOVEREIGN at block h+1 rather than stalling.
func TestHysteresisBoundary_RecoveringHardDAOutageReDegradesToSovereign(t *testing.T) {
	k, ctx := newTestKeeperCtx(t)
	ctx = withVoteExtensionsEnabledAt(ctx, 1)
	vals := newTestValidators(t, k, ctx, 4)

	p := k.Params
	const lastDAHeight = uint64(65)
	const startHeight = int64(100)
	require.NoError(t, k.FSMState.Set(ctx, types.StateRecovering))
	require.NoError(t, k.UnhealthyStreak.Set(ctx, 0))
	require.NoError(t, k.SafeBlocks.Set(ctx, p.RecoveryHysteresisWait))
	require.NoError(t, k.LastAnchoredRoot.Set(ctx, make([]byte, 32)))
	require.NoError(t, k.HEngramVerified.Set(ctx, lastDAHeight))
	require.NoError(t, k.HEngramVerifiedAtRecoveryEntry.Set(ctx, lastDAHeight))
	require.NoError(t, k.RecoveringEntryHeight.Set(ctx, uint64(startHeight-5)))
	require.NoError(t, k.HBtcAnchored.Set(ctx, 20))

	m0 := healthyBaseMetrics(p, 22, 20, lastDAHeight)
	m0.DaGap = uint64(startHeight) - lastDAHeight
	m0.IsDasFailed = true
	m0.IsAttestationFailed = true

	// Include a withdrawal tx in mempool: PrepareProposal filters it out while
	// RECOVERING; verify the absorbed RECOVERING block still commits with u=1.
	accepted, round, rejected, state, u := runBoundaryHeight(t, k, ctx, vals, startHeight, m0, 6, []byte("TX_WITHDRAWAL"))
	t.Logf("RECOVERING boundary h=%d: accepted=%v round=%d rejectedRounds=%d nextState=%s u=%d",
		startHeight, accepted, round, rejected, state, u)
	require.True(t, accepted, "RECOVERING must absorb degraded block h instead of deadlocking")
	require.Equal(t, int32(0), round)
	require.Equal(t, types.StateRecovering, state)
	require.Equal(t, uint64(1), u)

	// Block h+1: u+1 = 2 >= k_down -> demotes RECOVERING -> SOVEREIGN.
	m1 := healthyBaseMetrics(p, 22, 20, lastDAHeight)
	m1.DaGap = uint64(startHeight+1) - lastDAHeight
	m1.IsDasFailed = true
	m1.IsAttestationFailed = true

	accepted, round, rejected, state, u = runBoundaryHeight(t, k, ctx, vals, startHeight+1, m1, 6)
	t.Logf("RECOVERING boundary h=%d: accepted=%v round=%d rejectedRounds=%d nextState=%s u=%d",
		startHeight+1, accepted, round, rejected, state, u)
	require.True(t, accepted)
	require.Equal(t, types.StateSovereign, state)
	require.Equal(t, uint64(0), u)
}

// TestHysteresisBoundary_BackedOffFlapLevelDoesNotDeadlockAcrossReceiptWindow
// tests FlapLevel = 2 (k_eff = 8) when DA stalls starting right at
// da_gap = DA_THRESHOLD (30): blocks h+5..h+6 cross DA_THRESHOLD + 4 (34)
// before u reaches 7, yet every block must commit and h+7 must enter SUSPICIOUS.
func TestHysteresisBoundary_BackedOffFlapLevelDoesNotDeadlockAcrossReceiptWindow(t *testing.T) {
	k, ctx := newTestKeeperCtx(t)
	ctx = withVoteExtensionsEnabledAt(ctx, 1)
	vals := newTestValidators(t, k, ctx, 4)

	p := k.Params
	const lastDAHeight = uint64(70)
	const startHeight = int64(100) // initial da_gap = 30 == DAThreshold
	require.NoError(t, k.FSMState.Set(ctx, types.StateAnchored))
	require.NoError(t, k.FlapLevel.Set(ctx, 2)) // k_eff = 2 * 2^2 = 8
	require.NoError(t, k.UnhealthyStreak.Set(ctx, 0))
	require.NoError(t, k.HEngramVerified.Set(ctx, lastDAHeight))
	require.NoError(t, k.HBtcAnchored.Set(ctx, 20))

	for step := int64(0); step < 8; step++ {
		h := startHeight + step
		m := healthyBaseMetrics(p, 22, 20, lastDAHeight)
		m.DaGap = uint64(h) - lastDAHeight
		accepted, round, rejected, state, u := runBoundaryHeight(t, k, ctx, vals, h, m, 6)
		require.True(t, accepted, "height %d (da_gap=%d) must not stall", h, m.DaGap)
		require.Equal(t, int32(0), round)
		require.Equal(t, 0, rejected)
		if step < 7 {
			require.Equal(t, types.StateAnchored, state)
			require.Equal(t, uint64(step+1), u)
		} else {
			require.Equal(t, types.StateSuspicious, state)
			require.Equal(t, uint64(0), u)
		}
	}
}

// TestHysteresisBoundary_HealthyLayerReceiptStillEnforcedDuringAbsorption
// verifies that absorbing a P2P-only warning does NOT relax receipt checks for
// layers that the quorum still certifies as healthy (DA and BTC).
func TestHysteresisBoundary_HealthyLayerReceiptStillEnforcedDuringAbsorption(t *testing.T) {
	k, ctx := newTestKeeperCtx(t)
	ctx = withVoteExtensionsEnabledAt(ctx, 1)
	vals := newTestValidators(t, k, ctx, 4)

	p := k.Params
	const startHeight = int64(100)
	require.NoError(t, k.FSMState.Set(ctx, types.StateAnchored))
	require.NoError(t, k.UnhealthyStreak.Set(ctx, 0))
	require.NoError(t, k.HEngramVerified.Set(ctx, 60)) // stale DA receipt (lag 40)
	require.NoError(t, k.HBtcAnchored.Set(ctx, 20))

	// P2P warning only (CleanPeers < MinPeers), while DA is certified healthy!
	m := healthyBaseMetrics(p, 22, 20, 60)
	m.CleanPeers = p.MinPeers - 1
	m.DaGap = 0 // quorum says DA is healthy

	// Build a proposal claiming ANCHORED with the stale DA receipt (height 60).
	accepted, _, rejected, _, _ := runBoundaryHeight(t, k, ctx, vals, startHeight, m, 4)
	require.False(t, accepted, "stale DA receipt must still be rejected when quorum certifies DA healthy")
	require.Equal(t, 4, rejected)

	// Confirm empty-extension wire bytes check doesn't interfere with valid marshal.
	raw, err := proto.Marshal(m)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
}
