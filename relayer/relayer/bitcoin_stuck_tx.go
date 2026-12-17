package relayer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
)

const (
	// rebumpPct: a child is rebuilt only when the new target rate is at least this percent of the
	// rate of the last one, so that a flapping fee estimate does not make a new child per block.
	rebumpPct = 110
	// fallbackBoostPct: without a fee estimate (a fresh node, regtest) a boost targets this
	// percent of the parent's own rate, capped by MaxBoostFeeRate.
	fallbackBoostPct = 150
	// estimateTarget is the confirmation target of the fee estimate (next block).
	estimateTarget = 1
)

const (
	// maxSameHeightRetries is how many times a height is tried when something does not complete;
	// then the height is accepted and the next block tries again.
	maxSameHeightRetries = 3
	// maxChildDrops is how many consecutive drops of a child built for the same situation (batch,
	// rate, fees) are followed by an error and a pause: the node keeps refusing it for the same reason.
	maxChildDrops = 3
)

// dropKey is the situation a child is built for; a new batch, rate or fees change it.
type dropKey struct {
	batchID  uint64
	rate     int64
	foreign  int64
	replaced int64
}

type dropRecord struct {
	key    dropKey
	count  int
	reason string
}

// stuckTxNode is what the routine needs from the relayer's own node (provider.BitcoindClient).
type stuckTxNode interface {
	provider.ITxProvider
	GetMempoolEntry(ctx context.Context, txid chainhash.Hash) (*provider.MempoolEntry, error)
	EstimateSmartFee(ctx context.Context, confTarget int) (provider.FeeEstimate, error)
	SubmitPackage(ctx context.Context, txs []*wire.MsgTx) (*provider.PackageResult, error)
}

// childSigner signs a CPFP child (bitcointx.RelayerSigner).
type childSigner interface {
	SignChild(tx *wire.MsgTx, prevouts []*wire.TxOut) error
	PkScript() []byte
}

// stuckTxRoutine watches the batch the relayer submitted last: it rebroadcasts b when the node
// lost it, boosts it with a CPFP child after BoostAfterBlocks, and cancels it with cancel_b after
// CancelAfterBlocks. It reads the submission record on every block and keeps its own state only
// in that record, so a restart resumes where it stopped.
type stuckTxRoutine struct {
	chainID        string
	node           stuckTxNode
	store          *BitcoinSubmissionStore
	signer         childSigner
	relayerAddress string
	cfg            bitcointx.StuckTx
	feeCfg         bitcointx.FeeRate
	logger         hclog.Logger
	// mu is shared with SendTx: it is held around SendTx's store write and broadcast and around
	// this routine's re-check of the record and its send, so a batch cannot be replaced between
	// the check and the broadcast of the old one.
	mu *sync.Mutex
	// incomplete is set during a step when something did not finish for a reason that may pass
	// (the node did not answer): the step then fails and the same height is tried again.
	incomplete bool
	// retryHeight/retries bound the retries of one height (maxSameHeightRetries)
	retryHeight int64
	retries     int
	// dropped counts, per child kind, the consecutive drops of a child built for the same
	// situation (maxChildDrops)
	dropped [2]dropRecord

	doneBatch    uint64
	doneLogged   bool
	noRecordWarn uint64
	// legacyReported is the batch (id + 1) whose missing batch record was already reported
	legacyReported uint64
}

func newStuckTxRoutine(
	chainID string, node stuckTxNode, store *BitcoinSubmissionStore, signer childSigner, address string,
	cfg bitcointx.StuckTx, feeCfg bitcointx.FeeRate, logger hclog.Logger, mu *sync.Mutex,
) *stuckTxRoutine {
	if mu == nil {
		mu = new(sync.Mutex)
	}

	return &stuckTxRoutine{
		chainID: chainID, node: node, store: store, signer: signer, relayerAddress: address,
		cfg: cfg, feeCfg: feeCfg, logger: logger.Named("stuck_tx"), mu: mu,
	}
}

// run polls the node's tip until ctx ends and calls step when the height changes. It resumes
// from the persisted record: the first poll always acts.
func (r *stuckTxRoutine) run(ctx context.Context) {
	interval := time.Duration(r.cfg.PollIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = time.Duration(bitcointx.DefaultStuckTxPollSeconds) * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	last := int64(-1)

	for {
		last = r.poll(ctx, last)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// poll acts when the tip is not the one of the last successful step, and returns the height it
// has handled. A failure of the node leaves it unchanged, so the same height is tried again.
func (r *stuckTxRoutine) poll(ctx context.Context, last int64) int64 {
	if ctx.Err() != nil {
		return last
	}

	tip, err := r.node.GetTip(ctx)
	if err != nil {
		r.logger.Warn("stuck tx - tip not available", "err", err)

		return last
	}

	if tip.Height == last {
		return last
	}

	if err := r.step(ctx, tip.Height); err != nil {
		if r.retryHeight != tip.Height {
			r.retryHeight, r.retries = tip.Height, 0
		}

		r.retries++

		if r.retries < maxSameHeightRetries {
			r.logger.Warn("stuck tx - step incomplete, the same height is tried again", "height", tip.Height,
				"attempt", r.retries, "err", err)

			return last
		}

		r.logger.Error("stuck tx - giving up on this height after repeated failures, the next block tries again",
			"height", tip.Height, "attempts", r.retries, "err", err)
		telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "step_failed")
	}

	r.retryHeight, r.retries = 0, 0

	return tip.Height
}

// step is one pass at a new height. It returns an error when the node or the store did not answer
// or an action hit a failure that may pass; the same height is then tried again. What the node
// refuses for good is logged and handled at the next block.
func (r *stuckTxRoutine) step(ctx context.Context, height int64) error {
	r.incomplete = false

	if err := r.stepOnce(ctx, height); err != nil {
		return err
	}

	if r.incomplete {
		return errStepIncomplete
	}

	return nil
}

var errStepIncomplete = errors.New("an action did not complete, retrying")

func (r *stuckTxRoutine) stepOnce(ctx context.Context, height int64) error {
	sub, err := r.store.Get()
	if err != nil {
		return err
	}

	if sub == nil || len(sub.RawTx) == 0 {
		return nil
	}

	if sub.Conflict {
		r.logger.Debug("stuck tx - batch has a conflict, nothing to do", "batchID", sub.BatchID)

		return nil
	}

	b, err := decodeTx(sub.RawTx)
	if err != nil {
		r.logger.Error("stuck tx - stored batch tx is unreadable", "batchID", sub.BatchID, "err", err)

		return nil
	}

	bStatus, err := r.node.GetTxStatus(ctx, b.TxHash())
	if err != nil {
		return err
	}

	if bStatus.State == provider.TxStateConfirmed {
		r.logDone(sub, "batch mined", bStatus.BlockHeight)

		return nil
	}

	var (
		cancel       *wire.MsgTx
		cancelStatus provider.TxStatus
	)

	if len(sub.CancelRawTx) > 0 {
		if cancel, err = decodeTx(sub.CancelRawTx); err != nil {
			r.logger.Error("stuck tx - stored cancel tx is unreadable", "batchID", sub.BatchID, "err", err)
		} else {
			if cancelStatus, err = r.node.GetTxStatus(ctx, cancel.TxHash()); err != nil {
				return err
			}

			if cancelStatus.State == provider.TxStateConfirmed {
				r.logDone(sub, "cancel mined", cancelStatus.BlockHeight)

				return nil
			}
		}
	}

	if !sub.Accepted || sub.HSubmit == 0 {
		// An accepted batch whose H_submit is unknown (the tip was unavailable when it was
		// accepted) is the routine's even if the node has lost it: RelayerExecute already counts
		// it as submitted, so nothing else would rebroadcast, boost or cancel it.
		if !sub.Accepted && bStatus.State == provider.TxStateNotFound {
			// SendTx owns the broadcast until a broadcaster has accepted the batch
			r.logger.Debug("stuck tx - batch not accepted yet", "batchID", sub.BatchID)

			return nil
		}

		if sub, err = r.adopt(sub, height); err != nil || sub == nil {
			return err
		}
	}

	r.act(ctx, sub, b, bStatus, cancel, cancelStatus, height)

	return nil
}

func (r *stuckTxRoutine) act(
	ctx context.Context, sub *BitcoinSubmission, b *wire.MsgTx, bStatus provider.TxStatus,
	cancel *wire.MsgTx, cancelStatus provider.TxStatus, height int64,
) {
	cancelAt := sub.HSubmit + int64(r.cfg.CancelAfterBlocks)
	boostAt := sub.HSubmit + int64(r.cfg.BoostAfterBlocks)

	if cancel != nil && (sub.CancelStarted || height >= cancelAt) {
		r.cancelPhase(ctx, sub, b, bStatus, cancel, cancelStatus)

		return
	}

	if cancel == nil && height >= cancelAt && r.noRecordWarn != sub.BatchID+1 {
		r.noRecordWarn = sub.BatchID + 1

		r.logger.Warn("stuck tx - the batch is past its cancel height and has no cancel_b",
			"batchID", sub.BatchID)
	}

	inMempool := bStatus.State == provider.TxStateMempool

	if !inMempool {
		switch r.rebroadcastBatch(ctx, sub, b) {
		case rebroadcastMined:
			return
		case rebroadcastAccepted:
			inMempool = true
		case rebroadcastFailed:
		}
	}

	if height >= boostAt {
		r.boostPhase(ctx, sub, b, inMempool, height)
	}
}

// adopt takes over a batch the node knows although the record says it was not accepted (SendTx
// crashed, or the tip was unknown): H_submit becomes the current height, never lower than the
// real one.
func (r *stuckTxRoutine) adopt(sub *BitcoinSubmission, height int64) (*BitcoinSubmission, error) {
	var (
		out      BitcoinSubmission
		conflict bool
	)

	ok, err := r.store.Update(sub.BatchID, sub.TxID, func(s *BitcoinSubmission) {
		if s.Conflict {
			// a conflict is cleared only by an acceptance through SendTx
			conflict = true

			return
		}

		s.Accepted, s.AcceptedBy = true, 0

		if s.HSubmit == 0 {
			s.HSubmit = height
		}

		out = *s
	})
	if err != nil || !ok || conflict {
		return nil, err
	}

	r.logger.Info("stuck tx - H_submit was unknown, taken from the tip",
		"batchID", out.BatchID, "hSubmit", out.HSubmit)

	return &out, nil
}

func (r *stuckTxRoutine) logDone(sub *BitcoinSubmission, what string, height int64) {
	if r.doneLogged && r.doneBatch == sub.BatchID {
		return
	}

	r.doneBatch, r.doneLogged = sub.BatchID, true

	r.logger.Info("stuck tx - "+what+", nothing more to do", "batchID", sub.BatchID, "block", height)
}

// current reports whether the store still holds sub's batch without a conflict. It is checked
// right before every broadcast: a new batch replaces the record, and the old one is finished.
func (r *stuckTxRoutine) current(sub *BitcoinSubmission) bool {
	now, err := r.store.Get()
	if err != nil {
		r.logger.Warn("stuck tx - store not readable", "err", err)

		return false
	}

	return now != nil && now.BatchID == sub.BatchID && now.TxID == sub.TxID && !now.Conflict
}

// locked runs fn while the record still holds sub's batch without a conflict, with SendTx's
// lock held, so SendTx cannot store another batch in between.
func (r *stuckTxRoutine) locked(sub *BitcoinSubmission, fn func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.current(sub) {
		return false
	}

	fn()

	return true
}

type rebroadcastResult int

const (
	rebroadcastFailed rebroadcastResult = iota
	rebroadcastAccepted
	// rebroadcastMined: the node says b is in a chain block although its status did not.
	rebroadcastMined
)

// rebroadcastBatch sends b again.
func (r *stuckTxRoutine) rebroadcastBatch(
	ctx context.Context, sub *BitcoinSubmission, b *wire.MsgTx,
) rebroadcastResult {
	result := rebroadcastFailed

	r.locked(sub, func() {
		_, err := r.node.Broadcast(ctx, b)

		switch {
		case errors.Is(err, provider.ErrAlreadyInChain):
			// the status lookup missed it (a node still building its tx index): b is mined, and a
			// boost of it would only waste fees
			r.logger.Warn("stuck tx - the node says the batch is already in a block although its status "+
				"does not (is the tx index still being built?), nothing to do", "batchID", sub.BatchID)
			r.logDone(sub, "batch mined", 0)

			result = rebroadcastMined
		case classifySendError(err) == sendOK:
			r.logger.Info("stuck tx - batch was not in the mempool, rebroadcast", "batchID", sub.BatchID,
				"txid", sub.TxID)
			telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "rebroadcast")

			result = rebroadcastAccepted
		case errors.Is(err, provider.ErrMissingInputs):
			r.logger.Error("stuck tx - rebroadcast: inputs missing or spent", "batchID", sub.BatchID,
				"txid", sub.TxID, "err", err)
		default:
			r.logger.Warn("stuck tx - rebroadcast failed", "batchID", sub.BatchID, "txid", sub.TxID,
				"reason", rejectionReason(err), "err", err)

			if classifySendError(err) == sendTransient {
				r.incomplete = true
			}
		}
	})

	return result
}

// slot says which child of a submission a step works on.
type slot int

const (
	slotBoost slot = iota
	slotCancel
)

func (s slot) get(sub *BitcoinSubmission) *BitcoinBoost {
	if s == slotCancel {
		return sub.CancelBoost
	}

	return sub.Boost
}

func (s slot) set(sub *BitcoinSubmission, boost *BitcoinBoost) {
	if s == slotCancel {
		sub.CancelBoost = boost
	} else {
		sub.Boost = boost
	}
}

func (s slot) String() string {
	if s == slotCancel {
		return "cancel_b child"
	}

	return "boost"
}

// boostPhase makes sure b has a boost child at the current target rate.
func (r *stuckTxRoutine) boostPhase(
	ctx context.Context, sub *BitcoinSubmission, b *wire.MsgTx, inMempool bool, height int64,
) {
	parent, err := batchParent(sub, false)
	if err != nil {
		r.parentUnavailable(sub, "no boost for this batch", err)

		return
	}

	var (
		sibling, foreign, pkgRate int64
		found                     bool
	)

	if inMempool {
		own := ""
		if sub.Boost != nil {
			own = sub.Boost.TxID
		}

		if sibling, foreign, _, pkgRate, found, err = r.childrenFees(ctx, b.TxHash(), own); err != nil {
			r.logger.Warn("stuck tx - mempool entry of the batch not readable", "err", err)

			r.incomplete = true

			return
		}
	}

	// the child goes alone only to a b the node really has in its mempool; otherwise it goes as a
	// package with b, which the node refuses harmlessly when b is mined or its inputs are gone
	r.driveChild(ctx, sub, slotBoost, parent, b, inMempool && found, sibling, foreign, 0, pkgRate, height)
}

// childrenFees returns the fee all unconfirmed children of txid pay (total: a new child has to
// out-pay every one of them, our own earlier boost included, BIP125 rules 3 and 4), the part of it
// that is not the child ownID (foreign: what the rebuild trigger compares), the fee of txid together
// with all its descendants, the package rate of txid and its descendants in sat/kvB (0 when the node
// does not say), and whether the node has txid in its mempool. Fees are the modified
// fees, the ones the replacement rules count.
func (r *stuckTxRoutine) childrenFees(
	ctx context.Context, txid chainhash.Hash, ownID string,
) (total, foreign, withDescendants, pkgRate int64, found bool, err error) {
	entry, err := r.node.GetMempoolEntry(ctx, txid)
	if errors.Is(err, provider.ErrNotFound) {
		return 0, 0, 0, 0, false, nil
	}

	if err != nil {
		return 0, 0, 0, 0, false, err
	}

	for _, child := range entry.SpentBy {
		ce, err := r.node.GetMempoolEntry(ctx, child)
		if errors.Is(err, provider.ErrNotFound) {
			continue
		}

		if err != nil {
			return 0, 0, 0, 0, false, err
		}

		total += ce.ModifiedFee

		if child.String() != ownID {
			foreign += ce.ModifiedFee
		}
	}

	// the rate of b with everything that hangs on it, whoever's children these are
	if entry.DescendantSize > 0 {
		pkgRate = entry.DescendantFee * 1000 / entry.DescendantSize
	}

	return total, foreign, entry.DescendantFee, pkgRate, true, nil
}

// cancelPhase broadcasts cancel_b every block until it is mined; b is not rebroadcast any more.
// When the node refuses cancel_b alone (b, or b with its boost, pays more) the routine sends it
// together with a CPFP child of its own anchor as a package.
func (r *stuckTxRoutine) cancelPhase(
	ctx context.Context, sub *BitcoinSubmission, b *wire.MsgTx, bStatus provider.TxStatus,
	cancel *wire.MsgTx, cancelStatus provider.TxStatus,
) {
	if !sub.CancelStarted {
		ok, err := r.store.Update(sub.BatchID, sub.TxID, func(s *BitcoinSubmission) { s.CancelStarted = true })
		if err != nil {
			r.logger.Warn("stuck tx - could not record the cancel", "err", err)

			r.incomplete = true

			return
		}

		if !ok {
			return
		}

		sub.CancelStarted = true

		r.logger.Warn("stuck tx - batch is stuck, cancelling it", "batchID", sub.BatchID, "txid", sub.TxID)
	}

	if cancelStatus.State == provider.TxStateMempool {
		// cancel_b waits in the mempool: it gets a CPFP child like b did, and the child is sent
		// again when the node lost it
		r.boostCancel(ctx, sub, cancel)

		return
	}

	var (
		err   error
		class sendClass
	)

	if !r.locked(sub, func() {
		_, err = r.node.Broadcast(ctx, cancel)
		class = classifySendError(err)

		if class == sendOK {
			r.logger.Info("stuck tx - cancel_b broadcast", "batchID", sub.BatchID, "txid", cancel.TxHash())
			telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "cancel")
		}
	}) {
		return
	}

	switch class {
	case sendOK:
	case sendNonFinal:
		r.logger.Warn("stuck tx - cancel_b is not final yet, check that stuckTx.cancelAfterBlocks is the "+
			"value the batcher used", "batchID", sub.BatchID, "err", err)
	case sendMissingInputs:
		r.logger.Error("stuck tx - cancel_b: inputs missing or spent", "batchID", sub.BatchID, "err", err)
	case sendReplacement, sendFeeTooLow, sendRejected:
		r.logger.Warn("stuck tx - cancel_b alone was refused, trying it with a CPFP child",
			"batchID", sub.BatchID, "reason", rejectionReason(err), "err", err)

		r.cancelPackage(ctx, sub, bStatus, cancel, b)
	case sendTransient:
		r.logger.Warn("stuck tx - cancel_b broadcast failed, retrying", "batchID", sub.BatchID, "err", err)

		r.incomplete = true
	}
}

// boostCancel makes sure a cancel_b that sits in the mempool has a child at the current target
// rate (the same rules as the boost of b: capped, rebuilt on a rate rise or growing fees).
func (r *stuckTxRoutine) boostCancel(ctx context.Context, sub *BitcoinSubmission, cancel *wire.MsgTx) {
	parent, err := batchParent(sub, true)
	if err != nil {
		r.parentUnavailable(sub, "no boost for cancel_b", err)

		return
	}

	own := ""
	if sub.CancelBoost != nil {
		own = sub.CancelBoost.TxID
	}

	total, foreign, _, pkgRate, found, err := r.childrenFees(ctx, cancel.TxHash(), own)
	if err != nil {
		r.logger.Warn("stuck tx - mempool entry of cancel_b not readable", "err", err)

		r.incomplete = true

		return
	}

	// without an entry of cancel_b the child goes as a package with it
	r.driveChild(ctx, sub, slotCancel, parent, cancel, found, total, foreign, 0, pkgRate, 0)
}

func (r *stuckTxRoutine) cancelPackage(
	ctx context.Context, sub *BitcoinSubmission, bStatus provider.TxStatus, cancel, b *wire.MsgTx,
) {
	parent, err := batchParent(sub, true)
	if err != nil {
		r.parentUnavailable(sub, "no package for cancel_b", err)

		return
	}

	var replaced int64

	if bStatus.State == provider.TxStateMempool {
		if _, _, replaced, _, _, err = r.childrenFees(ctx, b.TxHash(), ""); err != nil {
			r.logger.Warn("stuck tx - mempool entry of the batch not readable", "err", err)

			r.incomplete = true

			return
		}
	}

	r.driveChild(ctx, sub, slotCancel, parent, cancel, false, 0, 0, replaced, 0, 0)
}

// driveChild builds (or reuses), stores and sends the child of kind. A stored child is sent
// again, not rebuilt, unless the target rate rose by rebumpPct or the fees it has to pay for
// (a sibling of b, what cancel_b replaces) grew since it was built: so a restart cannot make a
// second child for the same situation, and a changed situation is never stuck behind an old one.
func (r *stuckTxRoutine) driveChild(
	ctx context.Context, sub *BitcoinSubmission, kind slot, parent *txbuilder.Parent, signedParent *wire.MsgTx,
	parentInMempool bool, siblingFee, foreignFee, replacedFee, pkgRate, height int64,
) {
	prev := kind.get(sub)

	target, err := r.targetRate(ctx, parent)
	if err != nil {
		r.logger.Warn("stuck tx - no target rate", "err", err)

		r.incomplete = true

		return
	}

	// the parent with what already hangs on it (a foreign relayer's child, our own) pays the target:
	// nothing to build or replace, or the relayers would outbid each other up to the cap
	if parentInMempool && pkgRate >= target {
		r.logger.Debug("stuck tx - the package already pays the target rate, no child", "batchID", sub.BatchID,
			"kind", kind.String(), "target", target, "packageRate", pkgRate)

		return
	}

	parentRate := parent.Fee * 1000 / int64(parent.VSize)
	if (kind == slotBoost || parentInMempool) && target <= parentRate {
		r.logger.Debug("stuck tx - the parent already pays the target rate, no child", "batchID", sub.BatchID,
			"target", target, "batchRate", parentRate)

		return
	}

	rebuild := prev == nil || target*100 >= prev.FeeRateSatPerKvB*rebumpPct ||
		foreignFee > prev.SiblingFee || replacedFee > prev.ReplacedFee

	cur := prev

	key := dropKey{batchID: sub.BatchID, rate: target, foreign: foreignFee, replaced: replacedFee}

	if rebuild && prev == nil && r.dropped[kind].key == key && r.dropped[kind].count >= maxChildDrops {
		r.logger.Debug("stuck tx - the same child was dropped repeatedly, waiting for a new rate, fees or batch",
			"kind", kind.String(), "reason", r.dropped[kind].reason)

		return
	}

	if rebuild {
		cur, err = r.buildChild(ctx, parent, target, siblingFee, foreignFee, replacedFee, height)
		if err != nil {
			r.reportBuildError(sub, kind, err)

			return
		}

		// stored before it is sent: after a crash the same child is sent, no other is built
		ok, err := r.store.Update(sub.BatchID, sub.TxID, func(s *BitcoinSubmission) { kind.set(s, cur) })
		if err != nil {
			r.logger.Warn("stuck tx - could not store the child", "kind", kind.String(), "err", err)

			r.incomplete = true

			return
		}

		if !ok {
			return
		}
	} else if prev.Rejected != "" {
		r.logger.Debug("stuck tx - the last child was refused, waiting for a higher target rate or fees",
			"kind", kind.String(), "reason", prev.Rejected)

		return
	}

	if !rebuild && prev.Accepted {
		id, err := chainhash.NewHashFromStr(prev.TxID)
		if err != nil {
			r.logger.Error("stuck tx - the stored child has no valid txid", "kind", kind.String(), "txid", prev.TxID)

			return
		}

		st, err := r.node.GetTxStatus(ctx, *id)
		if err != nil {
			r.incomplete = true

			return
		}

		if st.State != provider.TxStateNotFound {
			return // known to the node
		}
	}

	r.sendChild(ctx, sub, kind, cur, signedParent, parentInMempool)
}

func (r *stuckTxRoutine) reportBuildError(sub *BitcoinSubmission, kind slot, err error) {
	switch {
	case errors.Is(err, txbuilder.ErrInsufficientFunds), errors.Is(err, errRelayerWalletEmpty):
		r.logger.Warn("stuck tx - the relayer wallet is low or empty, no "+kind.String(),
			"batchID", sub.BatchID, "relayerAddress", r.relayerAddress, "err", err)
		telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "wallet_low")
	case errors.Is(err, txbuilder.ErrFeeTooHigh), errors.Is(err, errBoostAboveCap):
		r.logger.Error("stuck tx - the "+kind.String()+" would pay more than the configured maximum, "+
			"the batch stays stuck until the cap is raised", "batchID", sub.BatchID, "err", err)
		telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "fee_cap")
	case errors.Is(err, errNodeDidNotAnswer):
		r.logger.Warn("stuck tx - could not build the "+kind.String()+", retrying", "batchID", sub.BatchID, "err", err)

		r.incomplete = true
	default:
		r.logger.Error("stuck tx - could not build the "+kind.String(), "batchID", sub.BatchID, "err", err)
	}
}

func (r *stuckTxRoutine) sendChild(
	ctx context.Context, sub *BitcoinSubmission, kind slot, boost *BitcoinBoost, parent *wire.MsgTx,
	parentInMempool bool,
) {
	child, err := decodeTx(boost.RawTx)
	if err != nil {
		r.logger.Error("stuck tx - stored child is unreadable", "kind", kind.String(), "err", err)

		return
	}

	r.locked(sub, func() {
		if parentInMempool {
			_, err = r.node.Broadcast(ctx, child)
		} else {
			err = r.submitPackage(ctx, parent, child)
		}

		r.handleChildResult(sub, kind, boost, err, !parentInMempool)
	})
}

// handleChildResult records what the node said about a child; the lock is held.
func (r *stuckTxRoutine) handleChildResult(
	sub *BitcoinSubmission, kind slot, boost *BitcoinBoost, err error, asPackage bool,
) {
	switch class := classifySendError(err); class {
	case sendOK:
		r.logger.Info("stuck tx - "+kind.String()+" accepted", "batchID", sub.BatchID, "child", boost.TxID,
			"feeRate", boost.FeeRateSatPerKvB, "fee", boost.FeeSats, "package", asPackage)

		if kind == slotCancel {
			telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "cancel")
		} else {
			telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "boost")
		}

		r.dropped[kind] = dropRecord{}

		r.markChild(sub, kind, boost, func(b *BitcoinBoost) { b.Accepted, b.Rejected = true, "" })
	case sendReplacement, sendRejected:
		r.logger.Error("stuck tx - "+kind.String()+" refused as a replacement",
			"batchID", sub.BatchID, "child", boost.TxID, "reason", rejectionReason(err), "err", err)
		telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "replacement_rejected")

		if kind == slotCancel {
			// cancel_b must go out: the next block builds a new child from fresh fees
			r.dropChild(sub, kind, boost)
		} else {
			// not retried at this rate; a higher rate or more fees to pay for builds another
			r.markChild(sub, kind, boost, func(b *BitcoinBoost) { b.Rejected = rejectionReason(err) })
		}
	case sendMissingInputs, sendFeeTooLow:
		// its relayer UTXO was spent, the anchor is gone, or the mempool minimum moved: this child
		// is dead, the next block builds a new one from fresh UTXOs
		r.logger.Warn("stuck tx - "+kind.String()+" dropped, a new one is built at the next block",
			"batchID", sub.BatchID, "child", boost.TxID, "reason", rejectionReason(err), "err", err)

		r.dropChild(sub, kind, boost)
		r.countDrop(sub, kind, boost, rejectionReason(err))
	default:
		r.logger.Warn("stuck tx - "+kind.String()+" not accepted, sent again at the next attempt",
			"batchID", sub.BatchID, "child", boost.TxID, "reason", rejectionReason(err), "err", err)

		r.incomplete = true
	}
}

func (r *stuckTxRoutine) markChild(sub *BitcoinSubmission, kind slot, boost *BitcoinBoost, mutate func(*BitcoinBoost)) {
	_, err := r.store.Update(sub.BatchID, sub.TxID, func(s *BitcoinSubmission) {
		// only the child that was sent: a newer one is not touched
		if cur := kind.get(s); cur != nil && cur.TxID == boost.TxID {
			mutate(cur)
		}
	})
	if err != nil {
		r.logger.Warn("stuck tx - could not store the child's state", "err", err)
	}
}

// countDrop counts a drop of a child built for the same situation as the last drop; the third
// one is reported once and the routine then builds no more of it until the situation changes.
func (r *stuckTxRoutine) countDrop(sub *BitcoinSubmission, kind slot, boost *BitcoinBoost, reason string) {
	key := dropKey{
		batchID: sub.BatchID, rate: boost.FeeRateSatPerKvB, foreign: boost.SiblingFee, replaced: boost.ReplacedFee,
	}

	rec := &r.dropped[kind]
	if rec.key != key {
		*rec = dropRecord{key: key}
	}

	rec.count++
	rec.reason = reason

	if rec.count == maxChildDrops {
		r.logger.Error("stuck tx - the node keeps refusing the "+kind.String()+", not building it again until the "+
			"rate, the fees or the batch change", "batchID", sub.BatchID, "reason", reason, "drops", rec.count)
		telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "child_dropped_repeatedly")
	}
}

func (r *stuckTxRoutine) dropChild(sub *BitcoinSubmission, kind slot, boost *BitcoinBoost) {
	_, err := r.store.Update(sub.BatchID, sub.TxID, func(s *BitcoinSubmission) {
		if cur := kind.get(s); cur != nil && cur.TxID == boost.TxID {
			kind.set(s, nil)
		}
	})
	if err != nil {
		r.logger.Warn("stuck tx - could not drop the child", "err", err)

		r.incomplete = true
	}
}

func (r *stuckTxRoutine) submitPackage(ctx context.Context, parent, child *wire.MsgTx) error {
	pkg, err := txbuilder.NewPackage(parent, child)
	if err != nil {
		return err
	}

	res, err := r.node.SubmitPackage(ctx, pkg.Txs())

	return packageChildError(res, err)
}

// packageChildError reduces the answer of submitpackage to what happened to the child. The error
// of submitpackage joins the refusals of every member, so an already-known parent would make a
// rejected child look like a success; the child's own result decides. Without per-transaction
// results the error is the node's answer to the whole call, minus the sentinels of the parent.
func packageChildError(res *provider.PackageResult, err error) error {
	if err == nil {
		return nil
	}

	if res == nil || len(res.Txs) == 0 {
		return err
	}

	childErr := res.Txs[len(res.Txs)-1].Error
	if childErr == "" {
		if res.Message == "success" {
			return nil
		}

		// the child was not evaluated or accepted although the package failed
		return fmt.Errorf("%w: %w: child has no result", provider.ErrRejected, provider.ErrPackageRejected)
	}

	msg := strings.ToLower(childErr)

	switch {
	case strings.Contains(msg, "txn-already-known"), strings.Contains(msg, "txn-already-in-mempool"):
		return provider.ErrAlreadyKnown
	case strings.Contains(msg, "already in block chain"), strings.Contains(msg, "already in utxo set"):
		return provider.ErrAlreadyInChain
	case strings.Contains(msg, "missing-inputs"), strings.Contains(msg, "missing inputs"),
		strings.Contains(msg, "bad-txns-inputs-missingorspent"):
		return fmt.Errorf("%w: %s", provider.ErrMissingInputs, childErr)
	default:
		return fmt.Errorf("%w: %w: %s", provider.ErrRejected, provider.ErrPackageRejected, childErr)
	}
}

var (
	errRelayerWalletEmpty = errors.New("the relayer wallet has no confirmed UTXO")
	errBoostAboveCap      = errors.New("the child pays more than the configured maximum")
	errNodeDidNotAnswer   = errors.New("the node did not answer")
)

// targetRate is the node's fee estimate for the next block, capped by MaxBoostFeeRate. Without
// an estimate it is the parent's own rate raised by fallbackBoostPct.
func (r *stuckTxRoutine) targetRate(ctx context.Context, parent *txbuilder.Parent) (int64, error) {
	var rate int64

	est, err := r.node.EstimateSmartFee(ctx, estimateTarget)

	switch {
	case err == nil:
		rate = est.FeeRate.SatPerKvB()
	case errors.Is(err, provider.ErrNoFeeEstimate):
		rate = parent.Fee * 1000 / int64(parent.VSize) * fallbackBoostPct / 100
	default:
		return 0, err
	}

	rate = min(rate, r.cfg.MaxBoostFeeRateSatPerKvB)

	return max(rate, 1), nil
}

// buildChild builds and signs a child of parent from the relayer's confirmed UTXOs, checks it
// against the caps and returns it as a record ready to be stored.
func (r *stuckTxRoutine) buildChild(
	ctx context.Context, parent *txbuilder.Parent, target, siblingFee, foreignFee, replacedFee, height int64,
) (*BitcoinBoost, error) {
	utxos, err := r.node.GetUtxos(ctx, r.relayerAddress)
	if err != nil {
		return nil, fmt.Errorf("%w: relayer utxos: %w", errNodeDidNotAnswer, err)
	}

	if len(utxos) == 0 {
		return nil, errRelayerWalletEmpty
	}

	script := r.signer.PkScript()
	candidates := make([]txbuilder.Input, 0, len(utxos))
	owned := make(map[wire.OutPoint]bool, len(utxos))

	for _, u := range utxos {
		candidates = append(candidates, txbuilder.Input{Utxo: u, PkScript: script})
		owned[u.OutPoint] = true
	}

	child, err := txbuilder.BuildChild(txbuilder.ChildParams{
		Parent:              *parent,
		TargetFeeRate:       target,
		Candidates:          candidates,
		ChangeScript:        script,
		MaxFee:              r.cfg.MaxBoostFeeSats,
		IncrementalRelayFee: r.feeCfg.IncrementalRelayFeeSatPerKvB,
		MinRelayFee:         r.feeCfg.MinRelayFeeSatPerKvB,
		SiblingFee:          siblingFee,
		ReplacedFee:         replacedFee,
	})
	if err != nil {
		return nil, err
	}

	if err := r.checkChild(child, parent, owned, script); err != nil {
		return nil, err
	}

	if err := r.signer.SignChild(child.Tx, child.Prevouts); err != nil {
		return nil, fmt.Errorf("sign child: %w", err)
	}

	raw, err := serializeTx(child.Tx)
	if err != nil {
		return nil, err
	}

	return &BitcoinBoost{
		TxID: child.Tx.TxHash().String(), RawTx: raw, FeeRateSatPerKvB: target, FeeSats: child.Fee, Height: height,
		SiblingFee: foreignFee, ReplacedFee: replacedFee,
	}, nil
}

// checkChild is the last look before a child is signed: it respects the fee caps, spends only
// the parent's anchor and UTXOs of the relayer, and pays everything but the fee back to the relayer.
func (r *stuckTxRoutine) checkChild(
	child *txbuilder.Child, parent *txbuilder.Parent, owned map[wire.OutPoint]bool, script []byte,
) error {
	if child.Fee > r.cfg.MaxBoostFeeSats {
		return fmt.Errorf("%w: %d sat, the maximum is %d sat", errBoostAboveCap, child.Fee, r.cfg.MaxBoostFeeSats)
	}

	parentHash := parent.Tx.TxHash()
	anchor := wire.OutPoint{Hash: parentHash, Index: child.AnchorIndex}

	var in, out int64

	for i, txIn := range child.Tx.TxIn {
		in += child.Prevouts[i].Value

		if i == 0 {
			if txIn.PreviousOutPoint != anchor {
				return errors.New("the first input of the child is not the anchor of the parent")
			}

			continue
		}

		if !owned[txIn.PreviousOutPoint] {
			return errors.New("the child spends an output that is not the relayer's")
		}
	}

	if len(child.Tx.TxOut) != 1 || !bytes.Equal(child.Tx.TxOut[0].PkScript, script) {
		return errors.New("the child does not pay its change back to the relayer")
	}

	out = child.Tx.TxOut[0].Value

	if in-out != child.Fee || child.Fee > r.cfg.MaxBoostFeeSats {
		return fmt.Errorf("%w: the child pays %d sat", errBoostAboveCap, in-out)
	}

	return nil
}

// batchParent returns b (or cancel_b) as the parent of a child, with the fee and size from the
// batch record.
// parentUnavailable reports why no child can be built for sub. A record without a batch record (one
// written before the routine existed) is reported once per batch as an error and a metric: the
// routine still rebroadcasts b and sends cancel_b alone, but boost and package cancel are skipped.
func (r *stuckTxRoutine) parentUnavailable(sub *BitcoinSubmission, what string, err error) {
	if !errors.Is(err, errNoBatchRecord) {
		r.logger.Warn("stuck tx - "+what, "batchID", sub.BatchID, "err", err)

		return
	}

	if r.legacyReported == sub.BatchID+1 {
		return
	}

	r.legacyReported = sub.BatchID + 1

	r.logger.Error("stuck tx - the submission has no batch record (stored before this version): no boost and "+
		"no package cancel for this batch; rebroadcast and cancel_b alone still work", "batchID", sub.BatchID)
	telemetry.UpdateRelayerBitcoinStuckTx(r.chainID, "step_failed")
}

var errNoBatchRecord = errors.New("the submission has no batch record")

func batchParent(sub *BitcoinSubmission, cancel bool) (*txbuilder.Parent, error) {
	if len(sub.BatchRecord) == 0 {
		return nil, errNoBatchRecord
	}

	batch, err := btcwallet.DecodeBatch(sub.BatchRecord)
	if err != nil {
		return nil, fmt.Errorf("batch record: %w", err)
	}

	if cancel {
		return txbuilder.CancelParent(batch)
	}

	return txbuilder.BatchParent(batch)
}

func decodeTx(raw []byte) (*wire.MsgTx, error) {
	var tx wire.MsgTx

	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}

	return &tx, nil
}

// sendClass is what a node's answer to a broadcast means for the routine.
type sendClass int

const (
	sendOK sendClass = iota
	// sendMissingInputs: an input does not exist or is spent.
	sendMissingInputs
	// sendNonFinal: the lock time has not been reached.
	sendNonFinal
	// sendReplacement: the node will not replace what the transaction conflicts with (or the
	// TRUC sibling), because the fee or the shape is not enough.
	sendReplacement
	// sendFeeTooLow: below the relay or mempool minimum.
	sendFeeTooLow
	// sendRejected: another policy or consensus refusal.
	sendRejected
	// sendTransient: the node did not answer properly; retry.
	sendTransient
)

func classifySendError(err error) sendClass {
	if err == nil || errors.Is(err, provider.ErrAlreadyKnown) || errors.Is(err, provider.ErrAlreadyInChain) {
		return sendOK
	}

	if errors.Is(err, provider.ErrMissingInputs) {
		return sendMissingInputs
	}

	msg := strings.ToLower(err.Error())

	switch {
	case strings.Contains(msg, "non-final"), strings.Contains(msg, "non-bip68-final"):
		return sendNonFinal
	case strings.Contains(msg, "insufficient fee"), strings.Contains(msg, "rejecting replacement"),
		strings.Contains(msg, "mempool-conflict"), strings.Contains(msg, "too many potential replacements"),
		strings.Contains(msg, "replacement-adds-unconfirmed"), strings.Contains(msg, "truc-violation"),
		strings.Contains(msg, "less fees than"):
		return sendReplacement
	case strings.Contains(msg, "min relay fee"), strings.Contains(msg, "mempool min fee"),
		strings.Contains(msg, "fee not met"):
		return sendFeeTooLow
	case errors.Is(err, provider.ErrRejected), errors.Is(err, provider.ErrPackageRejected):
		return sendRejected
	default:
		return sendTransient
	}
}
