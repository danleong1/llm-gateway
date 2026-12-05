// Package pricing turns token counts into cost.
package pricing

import "math"

// Price is USD per one million tokens.
type Price struct {
	Input  float64 `yaml:"input"`
	Output float64 `yaml:"output"`
}

// Micros returns the cost in micro-dollars, rounded up so estimates never
// undercount. USD per 1M tokens equals micro-dollars per token; prices are
// taken to the nano-dollar per token so the sum is exact integer arithmetic.
func (p Price) Micros(in, out int) int64 {
	nanos := int64(in)*nanosPerToken(p.Input) + int64(out)*nanosPerToken(p.Output)
	return (nanos + 999) / 1000
}

func nanosPerToken(usdPerMillion float64) int64 {
	return int64(math.Round(usdPerMillion * 1000))
}

// Table maps "provider/model" to its price. Unknown targets are free, which
// is right for local models.
type Table map[string]Price

func (t Table) Micros(target string, in, out int) int64 {
	return t[target].Micros(in, out)
}
