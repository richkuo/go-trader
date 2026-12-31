package optionengine

import (
	"fmt"
	"math"

	"trading-scheduler/strategyengine"
)

const (
	VolatilityWindow     = 14
	ModelNeedsVolatility = "volatility unavailable: model pricing needs measured volatility"

	riskFreeRate = 0.05
	daysPerYear  = 365.0
)

type Unavailable struct{ Reason string }

func (e *Unavailable) Error() string { return e.Reason }

func unavailable(format string, a ...any) error {
	return &Unavailable{Reason: fmt.Sprintf(format, a...)}
}

type Greeks struct {
	Delta float64 `json:"delta"`
	Gamma float64 `json:"gamma"`
	Theta float64 `json:"theta"`
	Vega  float64 `json:"vega"`
}

func Finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func FinitePositive(v float64) bool { return Finite(v) && v > 0 }

func normCDF(x float64) float64 { return 0.5 * (1 + math.Erf(x/math.Sqrt2)) }

func normPDF(x float64) float64 { return math.Exp(-0.5*x*x) / math.Sqrt(2*math.Pi) }

func modelTerms(spot, strike, days, vol float64) (years, root, d1, d2 float64) {
	years = days / daysPerYear
	root = math.Sqrt(years)
	drift := float64((riskFreeRate + float64(0.5*float64(vol*vol))) * years)
	d1 = (math.Log(spot/strike) + drift) / float64(vol*root)
	return years, root, d1, d1 - float64(vol*root)
}

func Price(spot, strike, days, vol float64, optionType string) float64 {
	call := optionType == "call"
	if days <= 0 || vol <= 0 || spot <= 0 {
		if call {
			return math.Max(spot-strike, 0)
		}
		return math.Max(strike-spot, 0)
	}
	years, _, d1, d2 := modelTerms(spot, strike, days, vol)
	discounted := float64(strike * math.Exp(-riskFreeRate*years))
	if call {
		return float64(spot*normCDF(d1)) - float64(discounted*normCDF(d2))
	}
	return float64(discounted*normCDF(-d2)) - float64(spot*normCDF(-d1))
}

func PriceGreeks(spot, strike, days, vol float64, optionType string) Greeks {
	if days <= 0 || vol <= 0 || spot <= 0 {
		return Greeks{}
	}
	years, root, d1, d2 := modelTerms(spot, strike, days, vol)
	density := normPDF(d1)
	delta := normCDF(d1)
	decay := -float64(float64(spot*density)*vol) / float64(2*root)
	carry := float64(float64(riskFreeRate*strike) * math.Exp(-riskFreeRate*years))
	var theta float64
	if optionType == "call" {
		theta = decay - float64(carry*normCDF(d2))
	} else {
		delta--
		theta = decay + float64(carry*normCDF(-d2))
	}
	gamma := 0.0
	if scale := float64(float64(spot*vol) * root); scale > 0 {
		gamma = density / scale
	}
	round := strategyengine.RoundDigits
	return Greeks{Delta: round(delta, 4), Gamma: round(gamma, 6), Theta: round(theta/daysPerYear, 2), Vega: round(float64(float64(spot*density)*root)/100, 2)}
}

func ModelInputs(spot, strike, days, vol float64) error {
	switch {
	case !FinitePositive(vol):
		return unavailable("%s", ModelNeedsVolatility)
	case !FinitePositive(spot):
		return unavailable("option model unavailable: spot is not positive")
	case !FinitePositive(strike):
		return unavailable("option model unavailable: strike is not positive")
	case !FinitePositive(days):
		return unavailable("option model unavailable: days to expiry are not positive")
	}
	return nil
}

func ModelMark(spot, strike, days, vol float64, optionType string) (float64, Greeks, error) {
	if err := ModelInputs(spot, strike, days, vol); err != nil {
		return 0, Greeks{}, err
	}
	price, greeks := Price(spot, strike, days, vol, optionType), PriceGreeks(spot, strike, days, vol, optionType)
	if !Finite(price) || price < 0 {
		return 0, Greeks{}, unavailable("option model unavailable: black-scholes price is not a finite non-negative amount")
	}
	if !Finite(greeks.Delta) || !Finite(greeks.Gamma) || !Finite(greeks.Theta) || !Finite(greeks.Vega) {
		return 0, Greeks{}, unavailable("option model unavailable: black-scholes greeks are not finite")
	}
	return price, greeks, nil
}

type Premium struct {
	Share  float64
	USD    float64
	Greeks Greeks
}

func ModelPremium(spot, strike, days, vol float64, optionType string) (Premium, error) {
	p, err := ExactModelPremium(spot, strike, days, vol, optionType)
	p.USD = strategyengine.RoundDigits(p.USD, 2)
	return p, err
}

func ExactModelPremium(spot, strike, days, vol float64, optionType string) (Premium, error) {
	if err := ModelInputs(spot, strike, days, vol); err != nil {
		return Premium{}, err
	}
	price := Price(spot, strike, days, vol, optionType)
	return Premium{Share: strategyengine.RoundDigits(price/spot, 6), USD: price,
		Greeks: PriceGreeks(spot, strike, days, vol, optionType)}, nil
}

type Volatility struct {
	Annual  float64
	Rank    float64
	HasRank bool
	Reason  string
}

func pythonSum(values []float64) float64 {
	sum, lost := 0.0, 0.0
	for _, v := range values {
		total := sum + v
		if math.Abs(sum) >= math.Abs(v) {
			lost += (sum - total) + v
		} else {
			lost += (v - total) + sum
		}
		sum = total
	}
	if lost != 0 && Finite(lost) {
		return sum + lost
	}
	return sum
}

func deviation(returns []float64) float64 {
	n := float64(len(returns))
	mean := pythonSum(returns) / n
	squares := make([]float64, len(returns))
	for i, r := range returns {
		squares[i] = float64((r - mean) * (r - mean))
	}
	return math.Sqrt(pythonSum(squares) / n)
}

func MeasuredVolatility(closes []float64, periodsPerYear float64) Volatility {
	if len(closes) < VolatilityWindow+1 {
		return Volatility{Reason: fmt.Sprintf("volatility unavailable: fewer than %d daily closes", VolatilityWindow+1)}
	}
	for _, v := range closes {
		if !FinitePositive(v) {
			return Volatility{Reason: "volatility unavailable: invalid daily close"}
		}
	}
	returns := make([]float64, len(closes)-1)
	for i := range returns {
		returns[i] = math.Log(closes[i+1] / closes[i])
	}
	scale := math.Sqrt(periodsPerYear)
	vol := float64(deviation(returns[len(returns)-VolatilityWindow:]) * scale)
	out := Volatility{Annual: strategyengine.RoundDigits(vol, 4)}
	if !FinitePositive(out.Annual) {
		return Volatility{Reason: "volatility unavailable: realized volatility is not positive"}
	}
	low, high := math.Inf(1), math.Inf(-1)
	for i := 0; i+VolatilityWindow <= len(returns); i++ {
		hv := float64(float64(deviation(returns[i:i+VolatilityWindow])*scale) * 100)
		low, high = math.Min(low, hv), math.Max(high, hv)
	}
	if !(high > low) {
		out.Reason = "iv rank unavailable: flat volatility range"
		return out
	}
	rank := (float64(vol*100) - low) / (high - low) * 100
	rank = strategyengine.RoundDigits(math.Min(math.Max(rank, 0), 100), 1)
	if !Finite(rank) {
		out.Reason = "iv rank unavailable: rank is not finite"
		return out
	}
	out.Rank, out.HasRank = rank, true
	return out
}
