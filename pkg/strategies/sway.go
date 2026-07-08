package strategies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"janus-bot/pkg/analytics"
	"janus-bot/pkg/polymarket"
	"janus-bot/pkg/trading"
)

// Continuous prediction window: the model is re-run every second while the
// seconds-remaining is in [swayPredictFloor, swayPredictCeil]. This replaces
// the old discrete slot grid ({60,30,20,15,10}±3) so the bot can enter at any
// second the confidence/edge/price line up, not just at coarse checkpoints.
// The bounds match the range the model is trained on (see REMAINING_TIMES in
// strategies/models.py) so inference never extrapolates past trained times.
const swayPredictCeil = 60  // start predicting at 60s remaining
const swayPredictFloor = 10 // stop predicting at 10s remaining

// Some Polymarket books (fast-moving ones) reject orders below 5 shares
// ("Size lower than the minimum: 5"); slower books accept smaller orders.
// Orders are sized naturally first; this is only the one-shot retry size
// after a min-size rejection (see TradeSignal.MinSizeFallback).
const minOrderShares = 5.0

// Marketable orders below $1 notional are rejected ("invalid amount for a
// marketable BUY order"). Stakes under this are bumped up to it, with a
// small margin for price rounding.
const minOrderNotional = 1.05

// stopLossOffset is the per-share price drop that triggers an exit.
const stopLossOffset = 0.20

// SwayPrediction holds one model inference result.
type SwayPrediction struct {
	Outcome         string  // "UP" or "DOWN"
	Confidence      float64 // 0.0 – 1.0
	RawPrediction   float64 // raw model output (>0.5 → UP)
	FeaturesOK      bool
	RemainingAtPred int
	Timestamp       time.Time

	// SpotLeadBps is the live Binance spot lead over the window open in basis
	// points, from the fusion predictor. Nil when the predictor didn't report
	// it (legacy sway model), so the spot-agreement gate knows to stand down.
	SpotLeadBps *float64

	// Raw JSON captured for the comprehensive trade log: the exact payload sent
	// to the model (price history, timing) and the exact predictor response
	// (outcome, probs, spot signals, full feature vector).
	ModelInputJSON  string
	ModelOutputJSON string
}

// priceTick is one order-book mid-price observation.
type priceTick struct {
	UnixTime int64   // absolute unix timestamp
	Price    float64 // UP-outcome mid-price (0.0 – 1.0)
}

// SwayStrategy uses the v2 sway model to predict market direction and place orders.
//
// Every tick it:
//  1. Records the current UP-outcome mid-price for each live market.
//  2. While the market sits in the prediction window (60s→10s remaining),
//     fires an async Python inference every second (one at a time per market)
//     that writes a SwayPrediction, so entries can happen at any second.
//  3. Checks open positions for two exit conditions (highest priority):
//     a. Stop-loss: best bid ≤ entry price − $0.20/share → sell all at best bid.
//     b. Outcome flip: fresh prediction now opposes the held outcome → sell all at best bid.
//  4. If no exit is needed, checks whether to open a new BUY position.
type SwayStrategy struct {
	*BaseStrategy

	// Rolling price history per market slug (UP outcome mid-prices only).
	historyMu    sync.Mutex
	priceHistory map[string][]priceTick

	// Latest prediction per market slug.
	predMu      sync.Mutex
	predictions map[string]*SwayPrediction

	// Continuous prediction bookkeeping (per market):
	//   predInFlight   — a python inference is currently running, so we don't
	//                    stack overlapping processes; the next fire waits for it.
	//   lastPredSecond — the seconds-remaining value we last fired at, so we
	//                    fire at most once per integer second.
	predInFlight   map[string]bool
	lastPredSecond map[string]int

	// Inventory and exposure tracking.
	ownedInventory map[string]float64
	marketExposure map[string]float64

	// Position details needed for sell logic.
	positionOutcome    map[string]string  // marketID → "UP" or "DOWN"
	positionEntryPrice map[string]float64 // marketID → weighted-average entry price per share

	// pendingOutcome bridges EvaluateV2 (knows outcome) → OnOrderPlaced (doesn't).
	pendingOutcome map[string]string

	maxMarketExposure float64 // fraction of balance; default 0.35
	minConfidence     float64 // minimum model confidence required to trade
	maxEntryPrice     float64 // skip buys priced above this (avoid negative-skew near-resolution bets)
	minEntryPrice     float64 // skip buys priced below this (avoid contrarian "wrong side" longshots)
	minEdge           float64 // required model-vs-market divergence (positive-EV margin)
	maxRemaining      int     // only trade at/under this many seconds remaining
	spotAgree         bool    // require spot-lead sign to agree with the bet direction
	minSizeRetryEdge  float64 // min edge to retry a min-size-rejected order at 5 shares

	// Spot-side exit: while holding a position, watch live Binance spot and
	// exit when it turns against the held outcome — the cause — instead of
	// waiting for the Polymarket bid to crash — the effect, which lags spot
	// by 2-17s. Also gates the book stop-loss: a bid below the stop is only
	// acted on if spot actually disagrees with the position (kills the
	// whipsaw stops that sold eventual winners at the bottom of book flickers).
	spotMon         *spotMonitor
	spotExitBps     float64        // exit when spot is against the position by >= this many bps (0 disables)
	spotExitTicks   int            // ...for this many consecutive strategy ticks
	spotAgainstTick map[string]int // marketID -> consecutive against-ticks

	// Low-balance recovery mode: below recoveryBalance, switch from the
	// edge-seeking [minEntryPrice, maxEntryPrice] band to buying near-certain
	// favorites in [recoveryMinPrice, recoveryMaxPrice] for small compounding
	// wins, with a wider per-market exposure fraction (recoveryExposure) so a
	// 5-share minimum order can fit at 0.9+ prices. The edge gate is relaxed
	// to "model must not disagree" (modelProb >= ask); confidence, spot-agree
	// and the stop-loss still apply.
	recoveryBalance  float64 // enter recovery mode below this balance; 0 disables
	recoveryMinPrice float64
	recoveryMaxPrice float64
	recoveryExposure float64 // fraction of balance per market while recovering
	inRecovery       bool    // last observed mode, for transition logging

	// Python invocation.
	pythonBin       string
	modelScriptPath string
	retrainScript   string
	asset           string // asset prefix sent to the predictor (e.g. "btc")

	// Loss-triggered retrain (mirrors late_entry.go pattern).
	lossScriptPath string
	proxyAddress   string
	lastLossCount  int
	retraining     bool
	retrainingMu   sync.Mutex // also guards tradeHaltUntil

	// Post-loss trading halt: when a new realised loss is detected, new BUYs
	// are paused until tradeHaltUntil (exits are still allowed). lossCooldown
	// is the halt duration; 0 disables the feature.
	lossCooldown   time.Duration
	tradeHaltUntil time.Time

	// tradeLogPath is a JSONL file where every trade's model input/output +
	// market data is appended.
	tradeLogPath string
	tradeLogMu   sync.Mutex

	// Session-wide prediction stats for dashboard display.
	sessionPredCount int
	sessionConfSum   float64
	sessionMu        sync.Mutex

	dashboard *analytics.Dashboard
}

// NewSwayStrategy creates and returns a configured SwayStrategy.
//
// Environment variables:
//
//	SWAY_PYTHON_BIN     – python executable (default: python3)
//	SWAY_USE_LEGACY     – "1"/"true" to fall back to the original sway model
//	                      (sway_model/sway_predict.py + retrain.py). By default
//	                      the live strategy uses the spot+market fusion model
//	                      (strategies/spot_predict.py + retrain_combined.py).
//	SWAY_SCRIPT_PATH    – override predictor path (wins over SWAY_USE_LEGACY)
//	SWAY_RETRAIN_SCRIPT – override retrain script path
//	SWAY_ASSET          – asset prefix for the predictor, e.g. "btc" (default: btc)
//	SWAY_MIN_CONF       – min model confidence to trade (default 0.20)
//	SWAY_MAX_PRICE      – max entry (ask) price; skip pricier bets (default 0.80)
//	SWAY_MIN_PRICE      – min entry (ask) price; skip cheaper contrarian bets (default 0.50)
//	SWAY_MIN_EDGE       – required model-vs-market divergence for +EV (default 0.05)
//	SWAY_MAX_REMAINING  – only trade at/under this seconds-remaining (default 60)
//	SWAY_SPOT_AGREE     – "0"/"false" to disable the spot-agreement gate
//	                      (default on: only bet UP when Binance spot is above
//	                      the window open, DOWN when below)
//	SWAY_LOSS_COOLDOWN_SEC – pause new BUYs this many seconds after a realised
//	                      loss (default 900; 0 disables)
//	SWAY_RECOVERY_BAL   – below this balance, trade the price-based recovery
//	                      band instead of the edge band (default 10; 0 disables)
//	SWAY_RECOVERY_MIN_PRICE / SWAY_RECOVERY_MAX_PRICE – recovery entry band
//	                      (defaults 0.90 / 0.95)
//	SWAY_RECOVERY_EXPOSURE – per-market exposure fraction while recovering
//	                      (default 0.65; must cover 5 shares at 0.9+ prices)
//	SWAY_RETRY_MIN_EDGE – if an order is rejected by a book's 5-share
//	                      minimum, retry once at 5 shares when the model-vs-ask
//	                      edge is at least this (default 0.10; -1 disables)
//	SWAY_SPOT_EXIT_BPS  – exit a position when live Binance spot moves against
//	                      it by at least this many bps vs the window open
//	                      (default 1.0; 0 disables the spot monitor entirely)
//	SWAY_SPOT_EXIT_TICKS – consecutive seconds the spot move must persist
//	                      before exiting (default 2)
//	SWAY_TRADE_LOG      – JSONL file for per-trade model input/output + market
//	                      data (default "trade_log.jsonl"; "off" disables)
// envFloat returns the float value of env var `key`, or `def` if unset/invalid.
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// envInt returns the int value of env var `key`, or `def` if unset/invalid.
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func NewSwayStrategy(engine trading.TradingEngine) *SwayStrategy {
	pythonBin := os.Getenv("SWAY_PYTHON_BIN")
	if pythonBin == "" {
		pythonBin = "python3"
	}

	// The spot+market fusion model (the strategy-research winner) is the live
	// default. Set SWAY_USE_LEGACY=1 to fall back to the original sway model.
	// Explicit SWAY_SCRIPT_PATH/SWAY_RETRAIN_SCRIPT overrides still win.
	useLegacy := os.Getenv("SWAY_USE_LEGACY") == "1" ||
		strings.EqualFold(os.Getenv("SWAY_USE_LEGACY"), "true")

	defaultScript := "strategies/spot_predict.py"
	defaultRetrain := "strategies/retrain_combined.py"
	if useLegacy {
		defaultScript = "sway_model/sway_predict.py"
		defaultRetrain = "sway_model/retrain.py"
		log.Printf("[Sway] SWAY_USE_LEGACY enabled — using legacy sway model")
	} else {
		log.Printf("[Sway] Using spot+market fusion model (Combined-GBM)")
	}

	scriptPath := os.Getenv("SWAY_SCRIPT_PATH")
	if scriptPath == "" {
		scriptPath = defaultScript
	}

	retrainScript := os.Getenv("SWAY_RETRAIN_SCRIPT")
	if retrainScript == "" {
		retrainScript = defaultRetrain
	}

	asset := os.Getenv("SWAY_ASSET")
	if asset == "" {
		asset = "btc"
	}

	lossScriptPath := os.Getenv("LOSS_SCRIPT_PATH")
	if lossScriptPath == "" {
		lossScriptPath = "tools/get_loss.py"
	}

	proxyAddress := os.Getenv("PROXY_ADDRESS")
	if proxyAddress == "" {
		log.Printf("[Sway] WARNING: PROXY_ADDRESS not set — loss-triggered retrain disabled")
	}

	// Entry gates (tuned on out-of-sample backtests). The old defaults only
	// bought outcomes already priced >=0.85 with no edge check, which forces
	// negative-skew "pennies at 0.9+" bets. New defaults require a positive-EV
	// divergence from the market and cap the entry price.
	// NB: minConf must stay low enough that it doesn't collide with maxEntryPrice
	// — a high confidence gate forces raw>=0.8, but then the market ask is usually
	// also high and gets rejected by the price cap, so almost nothing trades. The
	// real signal is the edge (model vs ask); confidence is just a coin-flip filter.
	minConf := envFloat("SWAY_MIN_CONF", 0.20)
	maxEntryPrice := envFloat("SWAY_MAX_PRICE", 0.80)
	// Floor on the entry ask: buying an outcome the market prices below ~0.50
	// means betting against the crowd's directional call. On fast 5-min BTC
	// markets the resting ask is usually better-informed than the model, so a
	// large modelProb-vs-ask "edge" at a low price is adverse selection, not
	// free money (e.g. buying at 0.34 then losing). Only take the market's
	// favored side, where the model additionally sees edge.
	minEntryPrice := envFloat("SWAY_MIN_PRICE", 0.50)
	minEdge := envFloat("SWAY_MIN_EDGE", 0.05)
	maxRemaining := envInt("SWAY_MAX_REMAINING", 60)
	// Spot-agreement gate (default on): only trade in the direction spot has
	// actually moved since the window open. Backtest on 999 OOS BTC markets:
	// win rate 82.9%→86.8%, per-bet edge +17%, by vetoing entries where the
	// model chases a Polymarket reprice that live spot doesn't corroborate.
	spotAgree := true
	if v := os.Getenv("SWAY_SPOT_AGREE"); v == "0" || strings.EqualFold(v, "false") {
		spotAgree = false
	}
	// Post-loss trading halt: pause new BUYs for this many seconds after a
	// realised loss is detected. Default 900s (~3 market windows). Set 0 to
	// disable.
	lossCooldown := time.Duration(envInt("SWAY_LOSS_COOLDOWN_SEC", 900)) * time.Second

	// Min edge to justify retrying a min-size-rejected order at 5 shares.
	minSizeRetryEdge := envFloat("SWAY_RETRY_MIN_EDGE", 0.10)

	// Spot-side exit thresholds. Calibration from the 2026-07-04/05 losses:
	// the boundary reversals that killed held positions were 1.6-5 bps moves
	// through the open; a 1.0 bps trigger with 2s persistence catches those
	// while ignoring sub-bp jitter.
	spotExitBps := envFloat("SWAY_SPOT_EXIT_BPS", 1.0)
	spotExitTicks := envInt("SWAY_SPOT_EXIT_TICKS", 2)

	// Low-balance recovery mode thresholds (see struct docs).
	recoveryBal := envFloat("SWAY_RECOVERY_BAL", 10.0)
	recoveryMinPrice := envFloat("SWAY_RECOVERY_MIN_PRICE", 0.90)
	// Ceiling 0.95, not 0.99: a win at 0.99 pays ~1 cent on a ~$1 stake while
	// a loss costs all of it — one loss erases 50+ wins. At 0.95 the worst
	// accepted risk/reward is ~5 cents per $1, still thin but 5x better.
	recoveryMaxPrice := envFloat("SWAY_RECOVERY_MAX_PRICE", 0.95)
	recoveryExposure := envFloat("SWAY_RECOVERY_EXPOSURE", 0.65)

	tradeLogPath := os.Getenv("SWAY_TRADE_LOG")
	if tradeLogPath == "" {
		tradeLogPath = "trade_log.jsonl" // on by default; set SWAY_TRADE_LOG=off to disable
	}
	if strings.EqualFold(tradeLogPath, "off") || strings.EqualFold(tradeLogPath, "none") {
		tradeLogPath = ""
	}

	log.Printf("[Sway] Initializing SwayStrategy | python=%s | script=%s | minConf=%.2f | minPrice=%.2f | maxPrice=%.2f | minEdge=%.2f | maxRem=%ds | spotAgree=%v | lossCooldown=%s | tradeLog=%q | stopLoss=$%.2f/share | recovery(bal<%.2f: %.2f-%.2f, expo %.0f%%)",
		pythonBin, scriptPath, minConf, minEntryPrice, maxEntryPrice, minEdge, maxRemaining, spotAgree, lossCooldown, tradeLogPath, stopLossOffset, recoveryBal, recoveryMinPrice, recoveryMaxPrice, recoveryExposure*100)

	s := &SwayStrategy{
		BaseStrategy:       NewBaseStrategy(engine),
		priceHistory:       make(map[string][]priceTick),
		predictions:        make(map[string]*SwayPrediction),
		predInFlight:       make(map[string]bool),
		lastPredSecond:     make(map[string]int),
		ownedInventory:     make(map[string]float64),
		marketExposure:     make(map[string]float64),
		positionOutcome:    make(map[string]string),
		positionEntryPrice: make(map[string]float64),
		pendingOutcome:     make(map[string]string),
		maxMarketExposure:  0.35,
		minConfidence:      minConf,
		maxEntryPrice:      maxEntryPrice,
		minEntryPrice:      minEntryPrice,
		minEdge:            minEdge,
		spotAgree:          spotAgree,
		minSizeRetryEdge:   minSizeRetryEdge,
		spotExitBps:        spotExitBps,
		spotExitTicks:      spotExitTicks,
		spotAgainstTick:    make(map[string]int),
		lossCooldown:       lossCooldown,
		recoveryBalance:    recoveryBal,
		recoveryMinPrice:   recoveryMinPrice,
		recoveryMaxPrice:   recoveryMaxPrice,
		recoveryExposure:   recoveryExposure,
		tradeLogPath:       tradeLogPath,
		maxRemaining:       maxRemaining,
		pythonBin:          pythonBin,
		modelScriptPath:    scriptPath,
		retrainScript:      retrainScript,
		asset:              asset,
		lossScriptPath:     lossScriptPath,
		proxyAddress:       proxyAddress,
		lastLossCount:      -1,
	}
	s.Config.RiskTolerance = 0.20

	// Live spot watcher for exits (see spot_monitor.go). Only runs I/O while
	// a position is held.
	if spotExitBps > 0 {
		s.spotMon = newSpotMonitor(asset)
		log.Printf("[Sway] Spot-exit monitor on: exit if spot is %.1f bps against the position for %d ticks; book stop-loss requires spot confirmation",
			spotExitBps, spotExitTicks)
	}

	// Retrain immediately on startup so the model reflects the latest market regime.
	s.triggerRetrain()

	// Periodic retrain every 5 hours regardless of loss activity.
	go func() {
		ticker := time.NewTicker(5 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			log.Printf("[Sway] Periodic 5-hour retrain triggered")
			s.triggerRetrain()
		}
	}()

	return s
}

func (ss *SwayStrategy) Name() string { return "Sway" }

func (ss *SwayStrategy) SetDashboard(d *analytics.Dashboard) {
	ss.dashboard = d
	if d != nil {
		// Show the active model immediately (before the first prediction fills
		// in the full identity), so the dashboard never sits on "(loading...)".
		name := "combined"
		if strings.Contains(ss.modelScriptPath, "sway_predict") {
			name = "sway"
		}
		d.SetModelInfo(&analytics.ModelInfo{Name: name})
	}
}

// EvaluateV2 is called every second by main.go.
func (ss *SwayStrategy) EvaluateV2(markets map[string]*polymarket.MarketBook) *TradeSignal {
	now := time.Now()
	windowStart := (now.Unix() / 300) * 300
	secondsRemaining := 300 - int(now.Unix()-windowStart)

	// ── Phase 1: collect price history + fire predictions (always) ───────────
	for cacheKey, book := range markets {
		if book == nil {
			continue
		}

		if !strings.HasSuffix(cacheKey, "-UP") {
			continue
		}

		marketID := cacheKey[:len(cacheKey)-3]
		marketStart, ok := swayParseMarketStart(marketID)
		if !ok {
			continue
		}

		elapsed := now.Unix() - marketStart
		if elapsed < 0 || elapsed > 310 {
			continue
		}

		midPrice := (book.BestBidParsed + book.BestAskParsed) / 2
		if midPrice <= 0 {
			continue
		}

		ss.historyMu.Lock()
		ss.priceHistory[marketID] = append(ss.priceHistory[marketID], priceTick{
			UnixTime: now.Unix(),
			Price:    midPrice,
		})
		ss.historyMu.Unlock()

		// Continuous cadence: fire an inference every second the market sits in
		// the prediction window, as long as one isn't already running for it.
		if secondsRemaining >= swayPredictFloor && secondsRemaining <= swayPredictCeil {
			ss.predMu.Lock()
			// Fire at most once per integer second, and never while a previous
			// inference for this market is still in flight (avoids stacking
			// python processes / Binance fetches).
			fire := !ss.predInFlight[marketID] && ss.lastPredSecond[marketID] != secondsRemaining
			if fire {
				ss.predInFlight[marketID] = true
				ss.lastPredSecond[marketID] = secondsRemaining
			}
			ss.predMu.Unlock()

			if fire {
				ss.retrainingMu.Lock()
				isRetraining := ss.retraining
				ss.retrainingMu.Unlock()

				if isRetraining {
					// Release the in-flight/second guard so the next tick retries
					// once the retrain finishes.
					ss.predMu.Lock()
					ss.predInFlight[marketID] = false
					ss.lastPredSecond[marketID] = 0
					ss.predMu.Unlock()
					log.Printf("[Sway] Skipping %ds prediction for %s — retrain in progress", secondsRemaining, marketID)
				} else {
					go func(mID string, mStart int64, el, rem int) {
						ss.runPrediction(mID, mStart, el, rem)
						ss.predMu.Lock()
						ss.predInFlight[mID] = false
						ss.predMu.Unlock()
					}(marketID, marketStart, int(elapsed), secondsRemaining)
				}
			}
		}
	}

	// ── Phase 2: sell checks — run regardless of time remaining ──────────────
	//
	// We always want to be able to exit a bad position even outside the 65s window,
	// so sell checks run before the time gate.
	if sig := ss.checkExits(markets, now); sig != nil {
		return sig
	}

	// ── Phase 3: buy — only in final 65 s ────────────────────────────────────
	if secondsRemaining > 65 {
		return &TradeSignal{ShouldTrade: false}
	}

	return ss.checkEntry(markets, now)
}

// checkExits scans open positions for stop-loss and outcome-flip conditions.
// Stop-loss takes priority over outcome flip.
func (ss *SwayStrategy) checkExits(markets map[string]*polymarket.MarketBook, now time.Time) *TradeSignal {
	for marketID, shares := range ss.ownedInventory {
		if shares < 0.5 {
			continue
		}

		heldOutcome := ss.positionOutcome[marketID]
		if heldOutcome == "" {
			continue
		}

		entryPrice := ss.positionEntryPrice[marketID]
		stopPrice := entryPrice - stopLossOffset

		// Get the live book for the outcome we're holding.
		book := markets[marketID+"-"+heldOutcome]
		if book == nil || book.BestBidParsed == 0 {
			continue
		}

		stopTriggered := book.BestBidParsed <= stopPrice

		// Spot-side exit: live Binance spot moving against the held outcome is
		// the leading signal — the book bid follows it by 2-17s. Track how many
		// consecutive ticks spot has been >= spotExitBps through the open on the
		// wrong side; exit once it persists spotExitTicks.
		spotFlip := false
		spotFresh := false
		leadBps := 0.0
		if ss.spotMon != nil {
			if start, ok := swayParseMarketStart(marketID); ok {
				if lead, open, fresh := ss.spotMon.leadFor(start); fresh && open > 0 {
					spotFresh = true
					leadBps = lead / open * 1e4
					against := (heldOutcome == "UP" && leadBps <= -ss.spotExitBps) ||
						(heldOutcome == "DOWN" && leadBps >= ss.spotExitBps)
					if against {
						ss.spotAgainstTick[marketID]++
					} else {
						ss.spotAgainstTick[marketID] = 0
					}
					spotFlip = ss.spotAgainstTick[marketID] >= ss.spotExitTicks
				}
			}
		}

		// The book stop-loss needs spot confirmation: a bid under the stop
		// while spot still favors the position is a book flicker, not a loss
		// (4 of the first 6 live stops sold eventual winners at the bottom).
		// Without fresh spot data the stop acts alone, as before.
		if stopTriggered && spotFresh {
			favorable := (heldOutcome == "UP" && leadBps > 0) ||
				(heldOutcome == "DOWN" && leadBps < 0)
			if favorable {
				log.Printf("[Sway] Stop suppressed | market=%s | bid %.2f <= stop %.2f but spot %+.2f bps still favors %s",
					marketID, book.BestBidParsed, stopPrice, leadBps, heldOutcome)
				stopTriggered = false
			}
		}

		// Outcome flip: fresh prediction (≤35s old, conf ≥ threshold) disagrees.
		flipTriggered := false
		ss.predMu.Lock()
		pred := ss.predictions[marketID]
		ss.predMu.Unlock()
		if pred != nil && pred.FeaturesOK &&
			pred.Outcome != heldOutcome &&
			pred.Confidence >= ss.minConfidence &&
			now.Sub(pred.Timestamp) <= 35*time.Second {
			flipTriggered = true
		}

		if !stopTriggered && !flipTriggered && !spotFlip {
			continue
		}

		reason := "outcome_flip"
		if stopTriggered {
			reason = "stop_loss"
		}
		if spotFlip {
			reason = "spot_flip"
		}

		// Sell as many shares as the best bid can absorb this tick.
		sellShares := math.Min(shares, book.BestBidSizeParsed*0.90)
		if sellShares < 0.5 {
			sellShares = shares // try anyway if liquidity is very low
		}

		spotNote := "n/a"
		if spotFresh {
			spotNote = fmt.Sprintf("%+.2f bps", leadBps)
		}
		log.Printf("[Sway] SELL | reason=%s | market=%s | held=%s | shares=%.1f | bid=%.4f | entry=%.4f | stopAt=%.4f | spot=%s",
			reason, marketID, heldOutcome, sellShares, book.BestBidParsed, entryPrice, stopPrice, spotNote)

		return &TradeSignal{
			ShouldTrade:        true,
			MarketID:           marketID,
			Side:               "SELL",
			Price:              book.BestBidParsed,
			Size:               sellShares,
			AvailableLiquidity: book.BestBidSizeParsed,
			Outcome:            heldOutcome,
		}
	}
	return nil
}

// checkEntry looks for a BUY opportunity based on the latest model prediction.
func (ss *SwayStrategy) checkEntry(markets map[string]*polymarket.MarketBook, now time.Time) *TradeSignal {
	ss.retrainingMu.Lock()
	isRetraining := ss.retraining
	haltUntil := ss.tradeHaltUntil
	ss.retrainingMu.Unlock()
	if isRetraining {
		log.Printf("[Sway] Retraining in progress — BUY paused")
		return &TradeSignal{ShouldTrade: false}
	}
	// Post-loss trading halt: skip new BUYs until the cooldown expires. Exits
	// (checkExits) already ran in EvaluateV2, so open positions can still close.
	if now.Before(haltUntil) {
		log.Printf("[Sway] Post-loss cooldown active — BUY paused (%.0fs left)", time.Until(haltUntil).Seconds())
		return &TradeSignal{ShouldTrade: false}
	}

	// Pick the entry regime for this tick. Below recoveryBalance the account
	// can't afford the edge band (a 5-share order at 0.5-0.8 doesn't fit 35%
	// exposure), so switch to the price-based recovery band: buy near-certain
	// favorites for small wins until the balance can fund the edge band again.
	// Recovery relaxes minEdge to 0 (model must not disagree with the ask) and
	// widens the per-market exposure fraction so 5 shares fit at 0.9+ prices.
	balance := ss.Engine.GetBalance()
	recovery := ss.recoveryBalance > 0 && balance < ss.recoveryBalance
	minEntry, maxEntry := ss.minEntryPrice, ss.maxEntryPrice
	minEdge, capFrac := ss.minEdge, ss.maxMarketExposure
	if recovery {
		minEntry, maxEntry = ss.recoveryMinPrice, ss.recoveryMaxPrice
		minEdge, capFrac = 0.0, ss.recoveryExposure
	}
	if recovery != ss.inRecovery {
		ss.inRecovery = recovery
		if recovery {
			log.Printf("[Sway] ⚠️ RECOVERY MODE — balance $%.2f < $%.2f: trading %.2f-%.2f favorites (expo %.0f%%) until the edge band is affordable",
				balance, ss.recoveryBalance, minEntry, maxEntry, capFrac*100)
		} else {
			log.Printf("[Sway] Recovery mode OFF — balance $%.2f: back to the %.2f-%.2f edge band", balance, minEntry, maxEntry)
		}
	}

	for cacheKey, book := range markets {
		if book == nil || book.BestAskParsed == 0 {
			continue
		}

		// If nobody is selling this outcome (empty ask side), the UP mid-price
		// signal becomes stale and can produce misleading sway — skip entirely.
		if book.BestAskSizeParsed < 1.0 {
			continue
		}

		var outcome, marketID string
		switch {
		case strings.HasSuffix(cacheKey, "-UP"):
			outcome = "UP"
			marketID = cacheKey[:len(cacheKey)-3]
		case strings.HasSuffix(cacheKey, "-DOWN"):
			outcome = "DOWN"
			marketID = cacheKey[:len(cacheKey)-5]
		default:
			continue
		}

		ss.predMu.Lock()
		pred := ss.predictions[marketID]
		ss.predMu.Unlock()

		if pred == nil || !pred.FeaturesOK {
			continue
		}
		if now.Sub(pred.Timestamp) > 35*time.Second {
			continue
		}
		if pred.RemainingAtPred > ss.maxRemaining {
			continue
		}
		if pred.Outcome != outcome || pred.Confidence < ss.minConfidence {
			continue
		}

		// Positive-EV divergence: the model's probability for THIS outcome must
		// exceed the market ask by at least minEdge. (RawPrediction is P(UP).)
		// This is the edge — buying where the crowd underprices the outcome —
		// rather than the old logic that just bought near-certain outcomes.
		modelProb := pred.RawPrediction
		if outcome == "DOWN" {
			modelProb = 1.0 - pred.RawPrediction
		}
		if modelProb-book.BestAskParsed < minEdge {
			continue
		}

		// Entry-price band. Normal mode avoids negative-skew near-resolution
		// bets (above maxEntryPrice one loss wipes ~12 wins) and contrarian
		// "wrong side" longshots (below minEntryPrice the resting ask is
		// usually better-informed than the model). Recovery mode deliberately
		// inverts this: it lives in the 0.9+ favorite band, accepting the
		// negative skew for a high win rate while the balance rebuilds.
		if book.BestAskParsed > maxEntry || book.BestAskParsed < minEntry {
			continue
		}

		// Spot-agreement gate: only trade in the direction the underlying spot
		// price has actually moved since the window open. The model can chase a
		// sudden Polymarket reprice against its own spot signal (2026-07-04
		// loss: bought DOWN while spot sat above the open); vetoing those
		// entries raised OOS win rate 82.9%→86.8%. Gate stands down when the
		// predictor didn't report a spot lead (legacy model).
		if ss.spotAgree && pred.SpotLeadBps != nil {
			lead := *pred.SpotLeadBps
			if (outcome == "UP" && lead <= 0) || (outcome == "DOWN" && lead >= 0) {
				continue
			}
		}

		// Placement-time freshness: the prediction's spot lead can be up to
		// 35s old and the order takes ~2s to land, so re-check the *live*
		// spot lead just before emitting the signal. A flip in that gap means
		// the book is collapsing and our limit would eat the crashed ask —
		// 7 of 8 losses on 2026-07-07 filled 4-47 cents under the decision
		// price exactly this way.
		if ss.spotAgree && ss.spotMon != nil {
			if start, ok := swayParseMarketStart(marketID); ok {
				if lead, open, fresh := ss.spotMon.leadFor(start); fresh && open > 0 {
					liveBps := lead / open * 1e4
					if (outcome == "UP" && liveBps <= 0) || (outcome == "DOWN" && liveBps >= 0) {
						log.Printf("[Sway] Placement veto | market=%s | %s entry but live spot is %+.2f bps (flipped since prediction)",
							marketID, outcome, liveBps)
						continue
					}
				}
			}
		}

		// Don't add to a position that's already on the opposite outcome.
		if existing := ss.positionOutcome[marketID]; existing != "" && existing != outcome {
			continue
		}

		currentExposure := ss.marketExposure[marketID]
		maxExposure := balance * capFrac
		if currentExposure >= maxExposure {
			continue
		}

		// Scale position by confidence above threshold: 0.5× at min conf → 1.0× at 100%.
		baseUSDC := ss.GetDynamicPositionSize()
		confScale := math.Min(1.0, (pred.Confidence-ss.minConfidence)/(1.0-ss.minConfidence)+0.5)
		positionUSDC := math.Min(baseUSDC*confScale, maxExposure-currentExposure)
		positionShares := positionUSDC / book.BestAskParsed

		// Never take more than 75% of the resting top-of-book liquidity.
		positionShares = math.Min(positionShares, book.BestAskSizeParsed*0.75)
		if positionShares < 0.5 {
			continue
		}
		positionUSDC = positionShares * book.BestAskParsed

		// Marketable orders need >= $1 notional. At small balances the 20%
		// stake falls under that (0.20 x $4.94 = $0.99) — bump to the minimum
		// rather than silently starving, as long as it fits the remaining
		// exposure headroom and the book's liquidity.
		if positionUSDC < minOrderNotional {
			if minOrderNotional > maxExposure-currentExposure {
				continue
			}
			positionUSDC = minOrderNotional
			positionShares = positionUSDC / book.BestAskParsed
			if positionShares > book.BestAskSizeParsed*0.75 {
				continue
			}
		}

		// Some (fast-moving) books enforce a 5-share exchange minimum, others
		// don't — so place the naturally-sized order first. Only if it gets
		// rejected for the minimum may the caller retry once at 5 shares, and
		// only when the setup is attractive enough (edge >= minSizeRetryEdge)
		// to justify staking ~2-3x the intended size, and the bumped order
		// still fits the exposure cap and top-of-book liquidity.
		minSizeFallback := 0.0
		if positionShares < minOrderShares &&
			modelProb-book.BestAskParsed >= ss.minSizeRetryEdge &&
			minOrderShares*book.BestAskParsed <= maxExposure-currentExposure &&
			minOrderShares <= book.BestAskSizeParsed*0.75 {
			minSizeFallback = minOrderShares
		}

		mode := "edge"
		if recovery {
			mode = "recovery"
		}
		log.Printf("[Sway] BUY | market=%s | outcome=%s | mode=%s | conf=%.1f%% | raw=%.4f | price=%.4f | shares=%.1f | stopLoss=%.4f | predAt=%ds",
			marketID, outcome, mode, pred.Confidence*100, pred.RawPrediction,
			book.BestAskParsed, positionShares, book.BestAskParsed-stopLossOffset, pred.RemainingAtPred)

		ss.pendingOutcome[marketID] = outcome

		// Comprehensive trade-log record: model input + output + market data +
		// gate + sizing, so a later loss can be traced to exactly this decision.
		logFields := map[string]interface{}{
			"market":       marketID,
			"outcome":      outcome,
			"side":         "BUY",
			"remaining_s":  pred.RemainingAtPred,
			"pred_age_s":   now.Sub(pred.Timestamp).Seconds(),
			"raw":          pred.RawPrediction,
			"confidence":   pred.Confidence,
			"model_prob":   modelProb,
			"edge":         modelProb - book.BestAskParsed,
			"gate":         map[string]interface{}{"min_conf": ss.minConfidence, "min_edge": minEdge, "min_price": minEntry, "max_price": maxEntry, "max_remaining": ss.maxRemaining, "spot_agree": ss.spotAgree, "recovery": recovery, "exposure_frac": capFrac},
			"book":         map[string]interface{}{"best_bid": book.BestBidParsed, "best_ask": book.BestAskParsed, "best_bid_size": book.BestBidSizeParsed, "best_ask_size": book.BestAskSizeParsed, "liquidity": book.LiquidityParsed},
			"sizing":       map[string]interface{}{"balance": balance, "base_usdc": baseUSDC, "conf_scale": confScale, "position_usdc": positionUSDC, "shares": positionShares, "entry_price": book.BestAskParsed, "current_exposure": currentExposure, "max_exposure": maxExposure, "min_size_fallback": minSizeFallback},
		}
		if pred.ModelInputJSON != "" {
			logFields["model_input"] = json.RawMessage(pred.ModelInputJSON)
		}
		if pred.ModelOutputJSON != "" {
			logFields["model_output"] = json.RawMessage(pred.ModelOutputJSON)
		}
		ss.logTradeEvent("BUY_DECISION", logFields)

		return &TradeSignal{
			ShouldTrade:        true,
			MarketID:           marketID,
			Side:               "BUY",
			Price:              book.BestAskParsed,
			Size:               positionShares,
			AvailableLiquidity: book.BestAskSizeParsed,
			Outcome:            outcome,
			MinSizeFallback:    minSizeFallback,
		}
	}
	return &TradeSignal{ShouldTrade: false}
}

// runPrediction copies the current price history, calls the Python model, and
// stores the result. Runs in a goroutine — never blocks EvaluateV2.
func (ss *SwayStrategy) runPrediction(marketID string, marketStart int64, elapsed int, remaining int) {
	// Warm the live spot watcher as soon as a market enters the prediction
	// window, so the placement-time freshness check in checkEntry has data
	// by the time an entry fires.
	if ss.spotMon != nil {
		ss.spotMon.watch(marketStart)
	}

	ss.historyMu.Lock()
	src := ss.priceHistory[marketID]
	history := make([]priceTick, len(src))
	copy(history, src)
	ss.historyMu.Unlock()

	if len(history) < 3 {
		log.Printf("[Sway] Skipping prediction for %s at %ds remaining: only %d price ticks",
			marketID, remaining, len(history))
		return
	}

	times := make([]float64, len(history))
	prices := make([]float64, len(history))
	for i, t := range history {
		times[i] = float64(t.UnixTime)
		prices[i] = t.Price
	}

	payload := map[string]interface{}{
		"times":        times,
		"prices":       prices,
		"market_start": float64(marketStart),
		"elapsed":      elapsed,
		"remaining":    remaining,
		"asset":        ss.asset, // ignored by sway_predict.py; used by spot_predict.py
	}
	inputJSON, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[Sway] Failed to marshal prediction input for %s: %v", marketID, err)
		return
	}

	cmd := exec.Command(ss.pythonBin, ss.modelScriptPath)
	cmd.Stdin = bytes.NewReader(inputJSON)

	out, err := cmd.Output()
	if err != nil {
		log.Printf("[Sway] Python inference failed for %s at %ds remaining: %v", marketID, remaining, err)
		return
	}

	var result struct {
		Outcome       string             `json:"outcome"`
		Confidence    float64            `json:"confidence"`
		RawPrediction float64            `json:"raw_prediction"`
		FeaturesOK    bool               `json:"features_computed"`
		Error         string             `json:"error"`
		SwayValues    map[string]float64 `json:"sway_values"`
		SwayAgreement float64            `json:"sway_agreement"`
		SwayMagnitude float64            `json:"sway_magnitude"`
		ShortLongDiv  float64            `json:"short_long_div"`
		TimeRemaining int                `json:"time_remaining"`
		// Combined (spot+market) model signals. SpotLeadBps is a pointer so a
		// predictor that doesn't report it (legacy sway model) is
		// distinguishable from a genuine zero lead.
		SpotLeadBps     *float64 `json:"spot_lead_bps"`
		SpotBarrierProb float64  `json:"spot_barrier_prob"`
		MarketPrice     float64 `json:"market_price"`
		SpotPrice       float64 `json:"spot_price"`
		SpotOpen        float64 `json:"spot_open"`
		// Model identity fields populated by sway_predict.py
		ModelVersion      string  `json:"model_version"`
		ModelAccuracy     float64 `json:"model_accuracy"`
		ModelR2           float64 `json:"model_r2"`
		ModelMarkets      int     `json:"model_markets"`
		ModelTrainingDate string  `json:"model_training_date"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		log.Printf("[Sway] Bad JSON from inference script for %s: %v | output: %s", marketID, err, string(out))
		return
	}

	if result.Error != "" {
		log.Printf("[Sway] Inference error for %s at %ds remaining: %s", marketID, remaining, result.Error)
	}

	swayByWindow := make(map[int]float64)
	windowKeys := map[string]int{"sway_10s": 10, "sway_15s": 15, "sway_20s": 20, "sway_30s": 30, "sway_60s": 60}
	for k, v := range result.SwayValues {
		if w, ok := windowKeys[k]; ok {
			swayByWindow[w] = v
		}
	}

	now := time.Now()

	pred := &SwayPrediction{
		Outcome:         result.Outcome,
		Confidence:      result.Confidence,
		RawPrediction:   result.RawPrediction,
		FeaturesOK:      result.FeaturesOK,
		RemainingAtPred: remaining,
		Timestamp:       now,
		SpotLeadBps:     result.SpotLeadBps,
		ModelInputJSON:  string(inputJSON),
		ModelOutputJSON: string(out),
	}

	ss.predMu.Lock()
	ss.predictions[marketID] = pred
	ss.predMu.Unlock()

	log.Printf("[Sway] PREDICTION | market=%s | %ds remaining | outcome=%s | confidence=%.1f%% | raw=%.4f | features=%v | model=%s",
		marketID, remaining, pred.Outcome, pred.Confidence*100, pred.RawPrediction, pred.FeaturesOK, result.ModelVersion)

	// Update session-level confidence rolling average.
	ss.sessionMu.Lock()
	if result.FeaturesOK {
		ss.sessionPredCount++
		ss.sessionConfSum += result.Confidence
	}
	avgConf := 0.0
	if ss.sessionPredCount > 0 {
		avgConf = ss.sessionConfSum / float64(ss.sessionPredCount)
	}
	predCount := ss.sessionPredCount
	ss.sessionMu.Unlock()

	spotLeadBps := 0.0
	if result.SpotLeadBps != nil {
		spotLeadBps = *result.SpotLeadBps
	}

	if ss.dashboard != nil {
		ss.dashboard.SetModelInfo(&analytics.ModelInfo{
			Name:      result.ModelVersion,
			Accuracy:  result.ModelAccuracy,
			AvgR2:     result.ModelR2,
			Markets:   result.ModelMarkets,
			TrainedAt: result.ModelTrainingDate,
			AvgConf:   avgConf,
			PredCount: predCount,
		})
		ss.dashboard.SetSwayState(&analytics.SwayModelState{
			MarketID:        marketID,
			Outcome:         result.Outcome,
			Confidence:      result.Confidence,
			RawPrediction:   result.RawPrediction,
			FeaturesOK:      result.FeaturesOK,
			RemainingAtPred: remaining,
			PredictedAt:     now,
			SwayValues:      swayByWindow,
			SwayAgreement:   result.SwayAgreement,
			SwayMagnitude:   result.SwayMagnitude,
			ShortLongDiv:    result.ShortLongDiv,
			SpotLeadBps:     spotLeadBps,
			SpotBarrierProb: result.SpotBarrierProb,
			MarketPrice:     result.MarketPrice,
			SpotPrice:       result.SpotPrice,
			SpotOpen:        result.SpotOpen,
			// Entry-gate thresholds (env-tuned) so the dashboard can show the
			// pass/fail of each condition and why a trade did/didn't fire.
			MinConf:         ss.minConfidence,
			MinEntryPrice:   ss.minEntryPrice,
			MaxEntryPrice:   ss.maxEntryPrice,
			MinEdge:         ss.minEdge,
			MaxRemaining:    ss.maxRemaining,
			// Sizing inputs.
			Balance:         ss.Engine.GetBalance(),
			BaseUSDC:        ss.GetDynamicPositionSize(),
			MaxExposureFrac: ss.maxMarketExposure,
		})
	}
}

// OnOrderPlaced updates inventory and position tracking after an order executes.
func (ss *SwayStrategy) OnOrderPlaced(marketID string, side string, price float64, size float64) {
	cost := price * size
	if side == "BUY" {
		// Weighted-average entry price across multiple fills.
		prevShares := ss.ownedInventory[marketID]
		newShares := prevShares + size
		if newShares > 0 {
			ss.positionEntryPrice[marketID] = (ss.positionEntryPrice[marketID]*prevShares + price*size) / newShares
		}
		ss.ownedInventory[marketID] = newShares
		ss.marketExposure[marketID] += cost

		// Capture which outcome this buy was for.
		if outcome, ok := ss.pendingOutcome[marketID]; ok {
			ss.positionOutcome[marketID] = outcome
			delete(ss.pendingOutcome, marketID)
		}

		// Start watching live spot for this window so exits can react to it.
		if ss.spotMon != nil {
			if start, ok := swayParseMarketStart(marketID); ok {
				ss.spotMon.watch(start)
			}
		}

		stopAt := ss.positionEntryPrice[marketID] - stopLossOffset
		log.Printf("[Sway] Order recorded | market=%s | BUY %.1f @ %.4f | avgEntry=%.4f | stopLoss=%.4f | exposure=$%.2f",
			marketID, size, price, ss.positionEntryPrice[marketID], stopAt, ss.marketExposure[marketID])
		ss.logTradeEvent("BUY_EXECUTED", map[string]interface{}{
			"market": marketID, "price": price, "size": size, "cost": cost,
			"avg_entry": ss.positionEntryPrice[marketID], "stop_loss": stopAt,
			"exposure": ss.marketExposure[marketID],
		})

	} else if side == "SELL" {
		// Detect loss before clearing position metadata.
		entryPrice := ss.positionEntryPrice[marketID]
		isLoss := entryPrice > 0 && price < entryPrice

		ss.ownedInventory[marketID] -= size
		if ss.ownedInventory[marketID] < 0.5 {
			ss.ownedInventory[marketID] = 0
			// Clear position metadata when fully exited.
			delete(ss.positionOutcome, marketID)
			delete(ss.positionEntryPrice, marketID)
		}
		ss.marketExposure[marketID] -= cost
		if ss.marketExposure[marketID] < 0 {
			ss.marketExposure[marketID] = 0
		}
		realizedPnL := (price - entryPrice) * size
		log.Printf("[Sway] Order recorded | market=%s | SELL %.1f @ %.4f | remaining=%.1f shares | exposure=$%.2f",
			marketID, size, price, ss.ownedInventory[marketID], ss.marketExposure[marketID])
		ss.logTradeEvent("SELL_EXECUTED", map[string]interface{}{
			"market": marketID, "price": price, "size": size,
			"entry_price": entryPrice, "realized_pnl": realizedPnL, "is_loss": isLoss,
		})

		if isLoss {
			log.Printf("[Sway] Loss detected on %s (sell %.4f < entry %.4f)", marketID, price, entryPrice)
			ss.startLossCooldown()
			go ss.triggerRetrain()
		}
	}

	if ss.dashboard != nil {
		ss.dashboard.RecordTrade(side, marketID, price, size)
		ss.dashboard.UpdatePosition(marketID, ss.ownedInventory[marketID], ss.marketExposure[marketID])
	}
}

// OnMarketWindowChange resets all per-window state when the 5-min window rolls over.
func (ss *SwayStrategy) OnMarketWindowChange() {
	ss.historyMu.Lock()
	ss.priceHistory = make(map[string][]priceTick)
	ss.historyMu.Unlock()

	ss.predMu.Lock()
	ss.predictions = make(map[string]*SwayPrediction)
	ss.predInFlight = make(map[string]bool)
	ss.lastPredSecond = make(map[string]int)
	ss.predMu.Unlock()

	ss.ownedInventory = make(map[string]float64)
	ss.marketExposure = make(map[string]float64)
	ss.positionOutcome = make(map[string]string)
	ss.positionEntryPrice = make(map[string]float64)
	ss.spotAgainstTick = make(map[string]int)
	ss.pendingOutcome = make(map[string]string)

	log.Printf("[Sway] Market window rolled over — all state reset")

	// Check for new losses and retrain if the count increased.
	go ss.checkAndRetrain()
}

// Reset clears all internal state (alias for OnMarketWindowChange).
func (ss *SwayStrategy) Reset() {
	ss.OnMarketWindowChange()
}

// logTradeEvent appends one JSON record to the trade log (SWAY_TRADE_LOG). Used
// for post-hoc "what went wrong" analysis: every decision/execution is captured
// with the model input, model output, and market data. No-op if disabled.
func (ss *SwayStrategy) logTradeEvent(event string, fields map[string]interface{}) {
	if ss.tradeLogPath == "" {
		return
	}
	rec := map[string]interface{}{
		"ts":    time.Now().UTC().Format(time.RFC3339Nano),
		"event": event,
	}
	for k, v := range fields {
		rec[k] = v
	}
	line, err := json.Marshal(rec)
	if err != nil {
		log.Printf("[Sway] trade-log marshal failed: %v", err)
		return
	}
	ss.tradeLogMu.Lock()
	defer ss.tradeLogMu.Unlock()
	f, err := os.OpenFile(ss.tradeLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("[Sway] trade-log open failed: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("[Sway] trade-log write failed: %v", err)
	}
}

// startLossCooldown pauses new BUYs for lossCooldown after a realised loss,
// so the bot stops opening positions immediately following a loss. Open
// positions can still be exited (checkExits is not gated). No-op if disabled.
func (ss *SwayStrategy) startLossCooldown() {
	if ss.lossCooldown <= 0 {
		return
	}
	until := time.Now().Add(ss.lossCooldown)
	ss.retrainingMu.Lock()
	// Extend, never shorten, an existing halt.
	if until.After(ss.tradeHaltUntil) {
		ss.tradeHaltUntil = until
	} else {
		until = ss.tradeHaltUntil
	}
	ss.retrainingMu.Unlock()

	log.Printf("[Sway] Post-loss trading halt — new BUYs paused for %s (until %s)",
		ss.lossCooldown, until.Format("15:04:05"))
	if ss.dashboard != nil {
		ss.dashboard.SetTradeHalt(until)
	}
}

// ── Retraining ───────────────────────────────────────────────────────────────

// triggerRetrain launches retrain.py in a background goroutine.
// It is a no-op if a retrain is already running.
func (ss *SwayStrategy) triggerRetrain() {
	ss.retrainingMu.Lock()
	if ss.retraining {
		ss.retrainingMu.Unlock()
		log.Printf("[Sway] Retrain already in progress — skipping")
		return
	}
	ss.retraining = true
	ss.retrainingMu.Unlock()

	if ss.dashboard != nil {
		ss.dashboard.SetRetraining(true)
	}

	go func() {
		defer func() {
			ss.retrainingMu.Lock()
			ss.retraining = false
			ss.retrainingMu.Unlock()
			if ss.dashboard != nil {
				ss.dashboard.SetRetraining(false)
			}
		}()

		log.Printf("[Sway] Retrain started (latest markets via %s)", ss.retrainScript)
		cmd := exec.Command(ss.pythonBin, ss.retrainScript)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			log.Printf("[Sway] Retrain failed: %v", err)
		} else {
			log.Printf("[Sway] Retrain complete — model updated")
		}
	}()
}

// checkAndRetrain calls get_loss.py and triggers a retrain if the loss count
// has increased since the last window change.
func (ss *SwayStrategy) checkAndRetrain() {
	if ss.proxyAddress == "" {
		return
	}

	cmd := exec.Command(ss.pythonBin, ss.lossScriptPath)
	cmd.Env = append(os.Environ(), "PROXY_ADDRESS="+ss.proxyAddress)
	out, err := cmd.Output()
	if err != nil {
		log.Printf("[Sway] get_loss.py failed: %v", err)
		return
	}

	countStr := strings.TrimSpace(string(out))
	count, err := strconv.Atoi(countStr)
	if err != nil {
		log.Printf("[Sway] get_loss.py returned non-integer: %q", countStr)
		return
	}

	if ss.lastLossCount < 0 {
		// First call — just record the baseline, don't retrain.
		ss.lastLossCount = count
		log.Printf("[Sway] Loss baseline: %d losses in last 3h", count)
		return
	}

	if count > ss.lastLossCount {
		log.Printf("[Sway] New loss detected (%d → %d losses)", ss.lastLossCount, count)
		ss.lastLossCount = count
		ss.startLossCooldown()
		ss.triggerRetrain()
	} else {
		ss.lastLossCount = count
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func swayParseMarketStart(slug string) (int64, bool) {
	parts := strings.Split(slug, "-")
	if len(parts) == 0 {
		return 0, false
	}
	ts, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil {
		return 0, false
	}
	return ts, true
}
