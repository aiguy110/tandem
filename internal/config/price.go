package config

import (
	"fmt"
	"math"
)

// ModelPrice gives the endpoint's list rates in USD per million tokens or
// speech characters. An omitted rate is unknown, not an explicitly free rate.
type ModelPrice struct {
	Input      *float64 `yaml:"input,omitempty" json:"input,omitempty"`
	Output     *float64 `yaml:"output,omitempty" json:"output,omitempty"`
	CacheRead  *float64 `yaml:"cacheRead,omitempty" json:"cacheRead,omitempty"`
	CacheWrite *float64 `yaml:"cacheWrite,omitempty" json:"cacheWrite,omitempty"`
	Characters *float64 `yaml:"characters,omitempty" json:"characters,omitempty"`
}

func (p *ModelPrice) validate(setting string) error {
	if p == nil {
		return nil
	}
	hasRate := false
	for _, field := range []struct {
		name string
		rate *float64
	}{
		{"input", p.Input}, {"output", p.Output}, {"cacheRead", p.CacheRead},
		{"cacheWrite", p.CacheWrite}, {"characters", p.Characters},
	} {
		if field.rate == nil {
			continue
		}
		hasRate = true
		if *field.rate < 0 || math.IsNaN(*field.rate) || math.IsInf(*field.rate, 0) {
			return fmt.Errorf("settings.%s.%s must be a finite, non-negative USD rate per million units", setting, field.name)
		}
	}
	if !hasRate {
		return fmt.Errorf("settings.%s must specify at least one rate", setting)
	}
	return nil
}
