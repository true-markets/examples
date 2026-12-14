package quoter

import (
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
)

// A period of an outcome chain is quoted by an ordinary Engine with outcomeState set. The desk
// prices the period (chain.go) and pushes the result in as the engine's reference, so the engine's
// usual halts pull every quote while the period can't be priced, and its usual loop (plan, send,
// drop copies, resync) does the rest. What differs is here: the ladder comes from fair value with
// a flag on every order (see buildOutcomeLadder), and the engine keeps count of the YES and NO
// shares it owns, which decide the flags.

// outcomeState is a period engine's outcome side. Under the engine's mu.
type outcomeState struct {
	noAsset string
	in      outcomeInput // the desk's latest push
	// yes and no are the shares owned: a balance read, plus every fill since. seeded is false
	// until the first read.
	yes, no decimal.Decimal
	seeded  bool
	// bidNote and askNote say why a side quotes less than its levels, for the screen.
	bidNote, askNote string
}

// outcomeInput is what the desk knows about the period that the engine doesn't.
type outcomeInput struct {
	Fair    float64
	TauSecs float64
	Params  ChainParams
	// ChainNet is the net position (YES - NO) of the chain's other live periods: they all bet on
	// the same move.
	ChainNet decimal.Decimal
}

// OutcomeStatus is a period's shares and limits, for the screen.
type OutcomeStatus struct {
	Yes     decimal.Decimal `json:"yes"`
	No      decimal.Decimal `json:"no"`
	Net     decimal.Decimal `json:"net"`
	Fair    float64         `json:"fair"`
	BidNote string          `json:"bidNote,omitempty"`
	AskNote string          `json:"askNote,omitempty"`
}

func (o *outcomeState) status() *OutcomeStatus {
	return &OutcomeStatus{Yes: o.yes, No: o.no, Net: o.yes.Sub(o.no), Fair: o.in.Fair, BidNote: o.bidNote, AskNote: o.askNote}
}

// applyFill moves the shares owned by one fill: a plain buy or sell moves YES, an OPEN_ON_FILL
// sell adds NO, a CLOSE_ON_FILL buy merges NO away.
func (o *outcomeState) applyFill(f Fill) {
	switch {
	case f.Flag == OpenOnFill:
		o.no = o.no.Add(f.Qty)
	case f.Flag == CloseOnFill:
		o.no = o.no.Sub(f.Qty)
	case f.Side == Buy:
		o.yes = o.yes.Add(f.Qty)
	default:
		o.yes = o.yes.Sub(f.Qty)
	}
}

// periodParams are the engine knobs a period runs with. Its own knobs are the chain's
// (ChainParams); these only turn off what doesn't apply to an outcome market.
func periodParams() Params {
	return Params{
		SizeUnit: SizeInBase,
		// The desk pushes a price every desk cycle; three missed means it has stopped.
		RefStaleMs: 1000,
		// Moves are measured in ticks instead: the chain's RequoteTicks (see minMoveLocked).
		ModifyThresholdBps: 0,
		// Fair value moves with every reference tick; the desk pushes it every 250ms.
		MinRequoteMs: 250,
	}
}

// minMoveLocked is the least price change a modify is worth: the chain's RequoteTicks on an
// outcome period, nothing on a spot book (its ModifyThresholdBps does the job there).
func (e *Engine) minMoveLocked() decimal.Decimal {
	if e.outcome == nil {
		return decimal.Zero
	}
	return outcomeTick.Mul(decimal.NewFromInt(int64(e.outcome.in.Params.RequoteTicks)))
}

// OnOutcome takes the desk's latest price for the period. fair becomes the engine's reference, so
// the engine quotes; OnReferenceProblem is the other half, when the period can't be quoted.
func (e *Engine) OnOutcome(in outcomeInput) {
	now := time.Now()
	mid := decimal.NewFromFloat(in.Fair).Round(6)
	e.mu.Lock()
	e.outcome.in = in
	e.ref = &reference.Tick{Reference: e.market.Symbol, Mid: mid, Bid: mid, Ask: mid, Time: now, Seen: now}
	e.refProblem = ""
	e.mu.Unlock()
	if e.journal != nil {
		e.journal.Mark(e.market.Symbol, mid, now) // fills' mark-outs, against fair value
	}
	e.Nudge()
}

// SyncShares sets the shares owned from the ledger's last balance read. It runs on the first read,
// and after that only while the book has no orders: with orders resting, a fill may land between
// the read and its drop copy, and the count kept from fills is the better one.
func (e *Engine) SyncShares() {
	if e.outcome == nil {
		return
	}
	yes, okYes := e.ledger.Balance(e.market.BaseAssetID)
	no, okNo := e.ledger.Balance(e.outcome.noAsset)
	if !okYes || !okNo {
		return
	}
	quiet := e.book.Len() == 0
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.outcome.seeded && !quiet {
		return
	}
	e.outcome.yes, e.outcome.no, e.outcome.seeded = yes, no, true
}

// Net is the period's position, YES - NO shares; zero for a spot book.
func (e *Engine) Net() decimal.Decimal {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.outcome == nil {
		return decimal.Zero
	}
	return e.outcome.yes.Sub(e.outcome.no)
}

// outcomeLadderLocked builds a period's ladder from the desk's last push.
func (e *Engine) outcomeLadderLocked() Ladder {
	o := e.outcome
	if !o.seeded {
		o.bidNote, o.askNote = "waiting for balances", "waiting for balances"
		return Ladder{}
	}
	in := outcomeLadderInput{
		Fair: o.in.Fair, TauSecs: o.in.TauSecs, Params: o.in.Params, Yes: o.yes, No: o.no,
		Realized: e.pos.realized, ChainNet: o.in.ChainNet,
		BudgetQuote: e.ledger.Budget(e.book, e.market.QuoteAssetID, decimal.Zero).Mul(feeHeadroom),
		BudgetYes:   e.ledger.Budget(e.book, e.market.BaseAssetID, decimal.Zero),
		BudgetNo:    e.ledger.Budget(e.book, o.noAsset, decimal.Zero),
	}
	// The average cost is known when every share held was bought by this engine; after a restart
	// the position is read from balances and its cost isn't, so the loss limit assumes the worst.
	if net := o.yes.Sub(o.no); !net.IsZero() && net.Equal(e.pos.qty) {
		c := e.pos.avgCost
		in.Cost = &c
	}
	l, bidNote, askNote := buildOutcomeLadder(in)
	o.bidNote, o.askNote = bidNote, askNote
	return l
}
