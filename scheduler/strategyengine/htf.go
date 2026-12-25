package strategyengine

import "fmt"

const (
	HTFStatusOK           = "ok"
	HTFStatusUnavailable  = "unavailable"
	HTFStatusSkipped      = "skipped"
	HTFStatusNotEvaluated = "not_evaluated"

	HTFEMAPeriod = 50
	HTFLimit     = HTFEMAPeriod + 10
)

var higherTimeframes = map[string]string{
	"1m": "15m", "5m": "1h", "15m": "1h", "30m": "4h", "1h": "4h", "4h": "1d", "1d": "1w", "1w": "1M",
}

func HigherTimeframe(timeframe string) string {
	if htf, ok := higherTimeframes[timeframe]; ok {
		return htf
	}
	return "4h"
}

// HTFBlock is the htf_filter block of a check result.
type HTFBlock struct {
	Status    string `json:"status"`
	Timeframe string `json:"timeframe"`
	Trend     int    `json:"trend"`
	Reason    string `json:"reason"`
}

func HTFSkipped(timeframe, strategy string) HTFBlock {
	return HTFBlock{Status: HTFStatusSkipped, Timeframe: HigherTimeframe(timeframe),
		Reason: fmt.Sprintf("open strategy %s is excluded from the higher-timeframe filter", strategy)}
}

func HTFNotEvaluated(timeframe, cause string) HTFBlock {
	return HTFBlock{Status: HTFStatusNotEvaluated, Timeframe: HigherTimeframe(timeframe), Reason: cause}
}

// HTFCloses reads the closes of one higher timeframe. Nil closes mean that no frame exists.
type HTFCloses func(htf string, limit int) ([]float64, error)

// FilterByHigherTimeframe removes a signal that opposes the trend of the higher timeframe. The indicators are nil when no trend is available.
func FilterByHigherTimeframe(signal int, symbol, timeframe string, fetch HTFCloses) (int, HTFBlock, map[string]float64) {
	htf := HigherTimeframe(timeframe)
	unavailable := func(format string, args ...any) (int, HTFBlock, map[string]float64) {
		return signal, HTFBlock{Status: HTFStatusUnavailable, Timeframe: htf, Reason: fmt.Sprintf(format, args...)}, nil
	}
	closes, err := fetch(htf, HTFLimit)
	if err != nil {
		return unavailable("fetching %s %s candles failed: %v", symbol, htf, err)
	}
	if closes == nil {
		return unavailable("no %s candle frame was returned for %s", htf, symbol)
	}
	rows := len(closes)
	if rows < HTFEMAPeriod {
		return unavailable("%d %s candles available for %s (need %d)", rows, htf, symbol, HTFEMAPeriod)
	}
	bad, nonpositive := 0, 0
	for _, v := range closes {
		if !isFinite(v) {
			bad++
		} else if v <= 0 {
			nonpositive++
		}
	}
	if bad > 0 {
		return unavailable("%d of %d %s close values for %s are not finite", bad, rows, htf, symbol)
	}
	if nonpositive > 0 {
		return unavailable("%d of %d %s close values for %s are not positive", nonpositive, rows, htf, symbol)
	}
	average, last := fixedLengthEMA(closes, HTFEMAPeriod, rows)[rows-1], closes[rows-1]
	if !isFinite(average) {
		return unavailable("the %s %s EMA or final close is not finite", symbol, htf)
	}
	trend := 0
	if last > average {
		trend = 1
	} else if last < average {
		trend = -1
	}
	if trend != 0 && signal != trend {
		signal = 0
	}
	return signal, HTFBlock{Status: HTFStatusOK, Timeframe: htf, Trend: trend},
		map[string]float64{"htf_trend": float64(trend), "htf_ema": roundDigits(average, 6), "htf_close": roundDigits(last, 6)}
}
