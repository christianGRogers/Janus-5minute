package strategies

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// spotMonitor polls Binance spot while positions are held so exits can react
// to the underlying price (the leading signal) instead of the Polymarket book
// (the lagging one). Evidence from 2026-07-04/05 live trading: spot repriced
// 2-17 seconds before the book on every boundary reversal, and the book's
// post-crash bid is where the old stop-loss was selling.
//
// The monitor goroutine only does I/O and caching; all trading decisions stay
// on the strategy tick, which reads leadFor() synchronously from the cache.
type spotMonitor struct {
	symbol string
	client *http.Client

	mu      sync.Mutex
	watched map[int64]bool    // window starts we need an open price for
	opens   map[int64]float64 // window start -> Binance 1s-kline open price
	price   float64           // latest spot price
	priceAt time.Time
}

// spotSymbolFor maps the strategy's asset prefix to a Binance symbol
// (mirrors strategies/spotcache.py symbol_for).
func spotSymbolFor(asset string) string {
	m := map[string]string{
		"btc": "BTCUSDT", "eth": "ETHUSDT", "sol": "SOLUSDT",
		"xrp": "XRPUSDT", "doge": "DOGEUSDT", "bnb": "BNBUSDT",
	}
	if s, ok := m[asset]; ok {
		return s
	}
	return "BTCUSDT"
}

func newSpotMonitor(asset string) *spotMonitor {
	sm := &spotMonitor{
		symbol:  spotSymbolFor(asset),
		client:  &http.Client{Timeout: 900 * time.Millisecond},
		watched: make(map[int64]bool),
		opens:   make(map[int64]float64),
	}
	go sm.run()
	return sm
}

// watch registers a market window so its open price gets fetched and the
// price poller runs. Called when a BUY fills.
func (sm *spotMonitor) watch(windowStart int64) {
	sm.mu.Lock()
	sm.watched[windowStart] = true
	sm.mu.Unlock()
}

// leadFor returns (spot - windowOpen, open, ok). ok is false until both the
// window open and a fresh (<3s) spot price are cached.
func (sm *spotMonitor) leadFor(windowStart int64) (lead, open float64, ok bool) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	open, haveOpen := sm.opens[windowStart]
	if !haveOpen || sm.priceAt.IsZero() || time.Since(sm.priceAt) > 3*time.Second {
		return 0, 0, false
	}
	return sm.price - open, open, true
}

func (sm *spotMonitor) run() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		sm.mu.Lock()
		var need []int64 // windows missing an open price
		active := false
		nowUnix := time.Now().Unix()
		for ws := range sm.watched {
			if nowUnix > ws+360 { // window long over; forget it
				delete(sm.watched, ws)
				delete(sm.opens, ws)
				continue
			}
			active = true
			if _, ok := sm.opens[ws]; !ok {
				need = append(need, ws)
			}
		}
		sm.mu.Unlock()

		if !active {
			continue
		}
		for _, ws := range need {
			if open, err := sm.fetchOpen(ws); err == nil {
				sm.mu.Lock()
				sm.opens[ws] = open
				sm.mu.Unlock()
			} else {
				log.Printf("[SpotMon] open fetch failed for window %d: %v", ws, err)
			}
		}
		if price, err := sm.fetchPrice(); err == nil {
			sm.mu.Lock()
			sm.price = price
			sm.priceAt = time.Now()
			sm.mu.Unlock()
		} else {
			log.Printf("[SpotMon] price fetch failed: %v", err)
		}
	}
}

// fetchOpen returns the Binance 1s-kline open at the window start — the same
// "price at the beginning of the range" the model uses for spot_lead.
func (sm *spotMonitor) fetchOpen(windowStart int64) (float64, error) {
	url := fmt.Sprintf("https://api.binance.com/api/v3/klines?symbol=%s&interval=1s&startTime=%d&limit=1",
		sm.symbol, windowStart*1000)
	resp, err := sm.client.Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var rows [][]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return 0, err
	}
	if len(rows) == 0 || len(rows[0]) < 2 {
		return 0, fmt.Errorf("no kline for window %d", windowStart)
	}
	openStr, ok := rows[0][1].(string)
	if !ok {
		return 0, fmt.Errorf("unexpected kline format")
	}
	var open float64
	if _, err := fmt.Sscanf(openStr, "%f", &open); err != nil {
		return 0, err
	}
	return open, nil
}

func (sm *spotMonitor) fetchPrice() (float64, error) {
	url := "https://api.binance.com/api/v3/ticker/price?symbol=" + sm.symbol
	resp, err := sm.client.Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		Price string `json:"price"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	var p float64
	if _, err := fmt.Sscanf(out.Price, "%f", &p); err != nil {
		return 0, err
	}
	return p, nil
}
