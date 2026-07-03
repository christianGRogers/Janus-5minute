package analytics

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// SwayModelState holds the latest sway model prediction and input features for display.
type SwayModelState struct {
	MarketID        string
	Outcome         string  // "UP" or "DOWN"
	Confidence      float64 // 0.0 – 1.0
	RawPrediction   float64
	FeaturesOK      bool
	RemainingAtPred int // seconds remaining when inference ran
	PredictedAt     time.Time

	// Per-window sway_last values (directional momentum, keyed by window seconds)
	SwayValues    map[int]float64 // e.g. {10: 0.084, 15: 0.062, 20: 0.051, 30: 0.031, 60: 0.015}
	SwayAgreement float64
	SwayMagnitude float64
	ShortLongDiv  float64

	// Combined (spot+market) model signals — populated when SwayValues is empty
	SpotLeadBps     float64
	SpotBarrierProb float64
	MarketPrice     float64 // UP-outcome market price (last)
	SpotPrice       float64 // latest underlying spot (e.g. BTCUSDT)
	SpotOpen        float64 // underlying price at market start (the strike)

	// Entry-gate thresholds (what the signals must clear to trade). Populated
	// from the strategy's env-tuned config so the dashboard can show, per
	// prediction, which conditions pass and why a trade did or didn't fire.
	MinConf       float64
	MinEntryPrice float64
	MaxEntryPrice float64
	MinEdge       float64
	MaxRemaining  int

	// Sizing inputs (how a potential trade's size is derived).
	Balance         float64 // current account balance
	BaseUSDC        float64 // GetDynamicPositionSize(): balance × risk tolerance
	MaxExposureFrac float64 // per-market exposure cap as a fraction of balance
}

// ModelInfo holds the currently loaded model's identity and live session stats.
type ModelInfo struct {
	Name      string  // "live", "4", "v4", etc.
	Accuracy  float64 // stored holdout overall accuracy (0 if unavailable)
	AvgR2     float64 // training avg R²
	Markets   int     // num_markets used in training
	TrainedAt string  // training_date from model metadata
	AvgConf   float64 // rolling avg confidence from current bot session
	PredCount int     // total predictions made this bot session
}

// Dashboard provides minimal, static terminal output that doesn't scroll visually
// All information is displayed in a locked dashboard format that updates in-place
type Dashboard struct {
	mu                    sync.Mutex
	lastUpdateTime        time.Time
	updateFrequencyMs     int

	// Current state
	currentTime           time.Time
	riskScore             float64
	safetyLevel           string
	riskMultiplier        float64
	lossMultiplier        float64
	combinedMultiplier    float64

	// Market positions
	positions             map[string]PositionInfo // marketID -> position

	// Account info
	balance               float64
	initialBalance        float64
	totalProfit           float64
	totalLoss             float64
	netPnL                float64

	// Loss cooldown
	activeCooldowns       map[string]CooldownInfo // marketID -> cooldown

	// Trading activity (last trade only)
	lastTradeSide         string
	lastTradeMarket       string
	lastTradePrice        float64
	lastTradeSize         float64
	lastTradeTime         time.Time

	// Current market info
	currentMarkets        map[string]MarketInfo // marketID -> current market data

	// Sway model state (latest prediction + features)
	swayState             *SwayModelState

	// Model identity and session performance
	modelInfo             *ModelInfo
	retraining            bool

	// Post-loss trading halt: new BUYs are paused until this time.
	tradeHaltUntil        time.Time

	// Validation shutdown-on-loss: model permanently stopped after a loss.
	stopped               bool
	stopReason            string
}

// MarketInfo holds current market book data
type MarketInfo struct {
	MarketID    string
	BidPrice    float64
	BidSize     float64
	AskPrice    float64
	AskSize     float64
	Liquidity   float64
	Spread      float64 // percentage
}

// PositionInfo holds current market position data
type PositionInfo struct {
	Shares     float64
	Cost       float64 // USDC spent
	LastPrice  float64
}

// CooldownInfo holds loss cooldown status
type CooldownInfo struct {
	RiskMultiplier float64
	ExpiresIn      time.Duration
}

// NewDashboard creates a new dashboard with minimal update frequency
func NewDashboard(initialBalance float64) *Dashboard {
	return &Dashboard{
		lastUpdateTime:     time.Now(),
		updateFrequencyMs:  1000, // Update every 1 second to keep logs minimal
		initialBalance:     initialBalance,
		balance:            initialBalance,
		positions:          make(map[string]PositionInfo),
		activeCooldowns:    make(map[string]CooldownInfo),
		currentMarkets:     make(map[string]MarketInfo),
	}
}

// ShouldUpdate checks if enough time has passed to warrant a display update
func (d *Dashboard) ShouldUpdate() bool {
	elapsed := time.Since(d.lastUpdateTime).Milliseconds()
	return elapsed >= int64(d.updateFrequencyMs)
}

// SetRiskState updates the current risk metrics
func (d *Dashboard) SetRiskState(riskScore float64, safetyLevel string, riskMultiplier, lossMultiplier, combined float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	d.currentTime = time.Now()
	d.riskScore = riskScore
	d.safetyLevel = safetyLevel
	d.riskMultiplier = riskMultiplier
	d.lossMultiplier = lossMultiplier
	d.combinedMultiplier = combined
}

// SetBalance updates account balance
func (d *Dashboard) SetBalance(balance float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	d.balance = balance
	d.netPnL = balance - d.initialBalance
	if d.netPnL > 0 {
		d.totalProfit = d.netPnL
	} else {
		d.totalLoss = -d.netPnL
	}
}

// UpdatePosition tracks or updates a market position
func (d *Dashboard) UpdatePosition(marketID string, shares float64, cost float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	if shares > 0.1 {
		d.positions[marketID] = PositionInfo{
			Shares:    shares,
			Cost:      cost,
			LastPrice: 0, // Will be updated separately
		}
	} else {
		delete(d.positions, marketID)
	}
}

// SetPositionPrice updates the last price for a position
func (d *Dashboard) SetPositionPrice(marketID string, price float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	if pos, exists := d.positions[marketID]; exists {
		pos.LastPrice = price
		d.positions[marketID] = pos
	}
}

// SetActiveCooldown tracks an active loss cooldown
func (d *Dashboard) SetActiveCooldown(marketID string, multiplier float64, expiresIn time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	if expiresIn > 0 {
		d.activeCooldowns[marketID] = CooldownInfo{
			RiskMultiplier: multiplier,
			ExpiresIn:      expiresIn,
		}
	} else {
		delete(d.activeCooldowns, marketID)
	}
}

// RecordTrade records the last trade executed
func (d *Dashboard) RecordTrade(side, marketID string, price, size float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	d.lastTradeSide = side
	d.lastTradeMarket = marketID
	d.lastTradePrice = price
	d.lastTradeSize = size
	d.lastTradeTime = time.Now()
}

// UpdateMarketData updates the current market book data
func (d *Dashboard) UpdateMarketData(marketID string, bidPrice, bidSize, askPrice, askSize, liquidity, spread float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.currentMarkets) >= 2{
		d.currentMarkets = make(map[string]MarketInfo) // Clear current markets before updating
	}
	d.currentMarkets[marketID] = MarketInfo{
		MarketID:  marketID,
		BidPrice:  bidPrice,
		BidSize:   bidSize,
		AskPrice:  askPrice,
		AskSize:   askSize,
		Liquidity: liquidity,
		Spread:    spread,
	}
}

// SetSwayState updates the displayed sway model prediction and input features.
func (d *Dashboard) SetSwayState(state *SwayModelState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.swayState = state
}

// SetModelInfo updates the currently loaded model's identity and session stats.
func (d *Dashboard) SetModelInfo(info *ModelInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.modelInfo = info
}

// SetRetraining marks whether the model is currently being retrained.
// While true, the MODEL section shows a retraining banner.
func (d *Dashboard) SetRetraining(v bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retraining = v
}

// SetTradeHalt records the time until which new BUYs are paused after a loss.
// While in the future, the MODEL section shows a post-loss halt banner.
func (d *Dashboard) SetTradeHalt(until time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tradeHaltUntil = until
}

// SetModelStopped marks the model as permanently halted after a loss
// (SWAY_SHUTDOWN_ON_LOSS validation mode).
func (d *Dashboard) SetModelStopped(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = true
	d.stopReason = reason
}

// Render outputs the dashboard to the terminal (static format that updates in place)
// Uses ANSI codes to clear lines and reposition cursor
func (d *Dashboard) Render() {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	if !d.ShouldUpdate() {
		return
	}
	
	d.lastUpdateTime = time.Now()
	
	// Clear screen and position at top (this creates the "locked" effect)
	// Using \033[H to go to home position and \033[2J to clear screen
	fmt.Fprint(os.Stdout, "\033[2J\033[H") // Clear screen and go home
	
	// ============ HEADER ============
	fmt.Printf("╔════════════════════════════════════════════════════════════════╗\n")
	fmt.Printf("║          🤖 JANUS TRADING BOT - LIVE DASHBOARD                 ║\n")
	fmt.Printf("╚════════════════════════════════════════════════════════════════╝\n\n")
	
	// ============ TIME & RISK SECTION ============
	fmt.Printf("⏰ TIME: %02d:%02d:%02d  |  ", d.currentTime.Hour(), d.currentTime.Minute(), d.currentTime.Second())
	fmt.Printf("RISK: %.4f (%s) → Position Multiplier: %.2f\n", d.riskScore, d.safetyLevel, d.riskMultiplier)
	
	// ============ LOSS COOLDOWN SECTION ============
	if len(d.activeCooldowns) > 0 {
		fmt.Printf("\n⚠️  LOSS COOLDOWNS ACTIVE:\n")
		for market, cooldown := range d.activeCooldowns {
			fmt.Printf("   • %s: %.2fx multiplier (expires in %.0fm)\n", market, cooldown.RiskMultiplier, cooldown.ExpiresIn.Minutes())
		}
	} else {
		fmt.Printf("\n✓  No active cooldowns\n")
	}
	
	// ============ ACCOUNT SECTION ============
	fmt.Printf("\n💰 ACCOUNT:\n")
	fmt.Printf("   Balance: $%.2f  |  P&L: $%.2f  |  Initial: $%.2f\n", d.balance, d.netPnL, d.initialBalance)
	
	// ============ MARKET DATA SECTION ============
	if len(d.currentMarkets) > 0 {
		fmt.Printf("\n📊 MARKET DATA (%d markets):\n", len(d.currentMarkets))
		for _, market := range d.currentMarkets {
			midPrice := (market.BidPrice + market.AskPrice) / 2
			if midPrice == 0 {
				midPrice = market.BidPrice
				if midPrice == 0 {
					midPrice = market.AskPrice
				}
			}
			fmt.Printf("   • %s: Bid $%.4f (%.0f) | Ask $%.4f (%.0f) | Spread: %.2f%% | Liquidity: $%.0f\n",
				market.MarketID, market.BidPrice, market.BidSize, market.AskPrice, market.AskSize, market.Spread, market.Liquidity)
		}
	} else {
		fmt.Printf("\n📊 MARKET DATA: Waiting for market data...\n")
	}
	
	// ============ POSITIONS SECTION ============
	if len(d.positions) > 0 {
		fmt.Printf("\n📈 POSITIONS (%d):\n", len(d.positions))
		for marketID, pos := range d.positions {
			marketValue := pos.Shares * pos.LastPrice
			pnl := marketValue - pos.Cost
			fmt.Printf("   • %s: %.0f shares @ $%.4f (cost: $%.2f, value: $%.2f, p/l: $%.2f)\n",
				marketID, pos.Shares, pos.LastPrice, pos.Cost, marketValue, pnl)
		}
	} else {
		fmt.Printf("\n📈 POSITIONS: None\n")
	}
	
	// ============ LAST TRADE SECTION ============
	if !d.lastTradeTime.IsZero() {
		elapsed := time.Since(d.lastTradeTime).Seconds()
		fmt.Printf("\n🔄 LAST TRADE: %s %.0f shares of %s @ $%.4f (%.0fs ago)\n",
			d.lastTradeSide, d.lastTradeSize, d.lastTradeMarket, d.lastTradePrice, elapsed)
	} else {
		fmt.Printf("\n🔄 LAST TRADE: None\n")
	}

	// ============ MODEL SECTION ============
	fmt.Printf("\n🧠 MODEL:\n")

	// Model identity + session stats row
	if d.modelInfo != nil {
		m := d.modelInfo
		qualStr := ""
		if m.Accuracy > 0 {
			qualStr = fmt.Sprintf("Acc=%.1f%%", m.Accuracy*100)
		} else if m.AvgR2 > 0 {
			qualStr = fmt.Sprintf("R²=%.4f", m.AvgR2)
		}
		confStr := "—"
		if m.PredCount > 0 {
			confStr = fmt.Sprintf("%.1f%%", m.AvgConf*100)
		}
		trainedStr := "unknown"
		if m.TrainedAt != "" {
			if t, err := time.Parse("2006-01-02 15:04:05 UTC", m.TrainedAt); err == nil {
				if eastern, locErr := time.LoadLocation("America/New_York"); locErr == nil {
					trainedStr = t.In(eastern).Format("2006-01-02 15:04 ET")
				} else {
					trainedStr = m.TrainedAt
				}
			} else {
				trainedStr = m.TrainedAt
			}
		}
		fmt.Printf("   Using: %-8s  Markets: %-5d  %-14s  Session: %d preds  Avg Conf: %s\n",
			m.Name, m.Markets, qualStr, m.PredCount, confStr)
		fmt.Printf("   Trained: %s\n", trainedStr)
	} else {
		fmt.Printf("   Using: (loading...)\n")
	}

	// Retraining banner — shown above prediction data when active
	if d.retraining {
		fmt.Printf("   ⏳ RETRAINING ON LATEST MARKETS — new BUY orders paused\n")
	}

	// Validation shutdown-on-loss takes priority over the timed cooldown banner.
	if d.stopped {
		fmt.Printf("   ⛔ MODEL STOPPED after a loss — trading disabled (%s)\n", d.stopReason)
	} else if remaining := time.Until(d.tradeHaltUntil); remaining > 0 {
		// Post-loss trading-halt banner — shown while the cooldown is active.
		fmt.Printf("   🛑 POST-LOSS HALT — new BUYs paused (%.0fs left; exits still allowed)\n", remaining.Seconds())
	}

	if d.swayState != nil && d.swayState.FeaturesOK {
		s := d.swayState
		age := time.Since(s.PredictedAt).Seconds()

		// Confidence bar (20 chars wide)
		filled := int(s.Confidence * 20)
		bar := ""
		for i := 0; i < 20; i++ {
			if i < filled {
				bar += "█"
			} else {
				bar += "░"
			}
		}

		fmt.Printf("   Market:     %s\n", s.MarketID)
		fmt.Printf("   Prediction: %-4s  Raw: %.4f  Conf: %.1f%%  [%s]\n",
			s.Outcome, s.RawPrediction, s.Confidence*100, bar)
		fmt.Printf("   Predicted at %ds remaining  (%.0fs ago)\n", s.RemainingAtPred, age)
		if len(s.SwayValues) > 0 {
			// Legacy sway model: per-window directional momentum.
			fmt.Printf("   Sway signals (last value per window):\n")
			for _, w := range []int{10, 15, 20, 30, 60} {
				v := s.SwayValues[w]
				dir := "+"
				if v < 0 {
					dir = ""
				}
				fmt.Printf("     %3ds: %s%.4f", w, dir, v)
			}
			fmt.Printf("\n")
			fmt.Printf("   Agreement: %+.3f  |  Magnitude: %.4f  |  S-L Div: %+.4f\n",
				s.SwayAgreement, s.SwayMagnitude, s.ShortLongDiv)
		} else {
			// Combined (spot+market) model: underlying + entry-gate decision.
			// Convert to the chosen outcome's view: modelProb is the model's
			// probability for that outcome, outcomeAsk its market price.
			modelProb := s.RawPrediction
			outcomeAsk := s.MarketPrice
			if s.Outcome == "DOWN" {
				modelProb = 1 - s.RawPrediction
				outcomeAsk = 1 - s.MarketPrice
			}
			edge := modelProb - outcomeAsk

			// Underlying spot vs the market-start strike.
			if s.SpotPrice > 0 {
				fmt.Printf("   Underlying: $%.0f  (start $%.0f, %+.1f bps)  |  Barrier P(UP): %.3f\n",
					s.SpotPrice, s.SpotOpen, s.SpotLeadBps, s.SpotBarrierProb)
			}

			// Entry gate: each condition vs its threshold, with a verdict.
			chk := func(ok bool) string {
				if ok {
					return "✓"
				}
				return "✗"
			}
			edgeOK := edge >= s.MinEdge
			priceOK := outcomeAsk >= s.MinEntryPrice && outcomeAsk <= s.MaxEntryPrice
			confOK := s.Confidence >= s.MinConf
			timeOK := s.RemainingAtPred <= s.MaxRemaining
			verdict := "TRADE ✅"
			if !(edgeOK && priceOK && confOK && timeOK) {
				reason := "conf"
				switch {
				case !edgeOK:
					reason = "edge"
				case !priceOK:
					reason = "price"
				case !timeOK:
					reason = "timing"
				}
				verdict = "NO TRADE (" + reason + ")"
			}
			fmt.Printf("   Entry gate for %s @ ask %.3f (model %.3f):\n", s.Outcome, outcomeAsk, modelProb)
			fmt.Printf("     edge %+.3f ≥ %.2f %s   price %.3f ∈ [%.2f,%.2f] %s   conf %.0f%% ≥ %.0f%% %s   %ds ≤ %ds %s\n",
				edge, s.MinEdge, chk(edgeOK),
				outcomeAsk, s.MinEntryPrice, s.MaxEntryPrice, chk(priceOK),
				s.Confidence*100, s.MinConf*100, chk(confOK),
				s.RemainingAtPred, s.MaxRemaining, chk(timeOK))
			fmt.Printf("     → %s\n", verdict)

			// Sizing: base (balance×risk) scaled by confidence, capped by
			// per-market exposure. Matches checkEntry's sizing math.
			confScale := (s.Confidence-s.MinConf)/(1.0-s.MinConf) + 0.5
			if confScale > 1.0 {
				confScale = 1.0
			}
			if confScale < 0 {
				confScale = 0
			}
			projUSDC := s.BaseUSDC * confScale
			capUSDC := s.Balance * s.MaxExposureFrac
			if projUSDC > capUSDC {
				projUSDC = capUSDC
			}
			projShares := 0.0
			if outcomeAsk > 0 {
				projShares = projUSDC / outcomeAsk
			}
			fmt.Printf("     size: $%.2f base × %.2f conf = $%.2f → ~%.1f sh  (cap $%.2f)\n",
				s.BaseUSDC, confScale, projUSDC, projShares, capUSDC)
		}
	} else if d.swayState != nil && !d.swayState.FeaturesOK {
		fmt.Printf("   Waiting for sufficient price history...\n")
	} else {
		fmt.Printf("   No prediction yet (fires every second from 60s to 10s remaining)\n")
	}

	fmt.Printf("\n────────────────────────────────────────────────────────────────\n\n")
}

// RenderMinimal outputs a one-line status update (for frequent checking)
func (d *Dashboard) RenderMinimal() {
	d.mu.Lock()
	defer d.mu.Unlock()
	
	fmt.Printf("[%02d:%02d:%02d] Risk: %.4f (%s) → %.2fx | Balance: $%.2f | Positions: %d | Last: %s %s\n",
		d.currentTime.Hour(), d.currentTime.Minute(), d.currentTime.Second(),
		d.riskScore, d.safetyLevel, d.combinedMultiplier,
		d.balance, len(d.positions),
		d.lastTradeSide, d.lastTradeMarket,
	)
}

// GetPositionCount returns number of active positions
func (d *Dashboard) GetPositionCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.positions)
}

// GetNetPnL returns current net P&L
func (d *Dashboard) GetNetPnL() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.netPnL
}
