package modelcall

import (
	"cmp"
	"encoding/json"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	tandem "github.com/aiguy110/tandem"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

const unitsPerRate = 1_000_000

// estimateCost runs once on the host that made the call, after reading usage.
func (c *Call) estimateCost() {
	row := &c.row
	if row.ServedOn != "" {
		return
	}
	switch row.Billing {
	case config.BillingSubscription:
		// A subscription's recorded estimate is its list-price equivalent,
		// not a charge. If that can't be calculated, preserve any reported cost.
	case config.BillingPayPerUse:
		if row.CostUSD != nil {
			return
		}
	default:
		return
	}

	price, multiplier := c.price, 1.0
	if price == nil {
		if c.priceProvider == "" {
			return
		}
		model := cmp.Or(row.ServedModel, c.endpointModel, row.RequestedModel)
		listed := catalogPrice(c.priceProvider, model)
		if listed == nil {
			return
		}
		price, multiplier = listed.rates(c.started, float64(value(row.InputTokens))+
			float64(value(row.CacheReadTokens))+float64(value(row.CacheWriteTokens)))
	}
	if cost, ok := usageCost(row, price); ok {
		cost *= multiplier
		if !math.IsInf(cost, 0) {
			row.CostUSD, row.CostSource = &cost, "estimated"
		}
	}
}

func usageCost(row *store.InferenceCall, price *config.ModelPrice) (float64, bool) {
	if row.Kind == "speech" {
		// Characters are counted before the request, not reported by the
		// provider. A failed request isn't evidence that they were used.
		if row.Outcome != store.InferenceOK || row.Characters == nil || price.Characters == nil {
			return 0, false
		}
		return float64(*row.Characters) / unitsPerRate * *price.Characters, true
	}
	if row.InputTokens == nil || (row.OutputTokens == nil && row.Kind != "embedding") {
		return 0, false
	}
	var cost float64
	for _, part := range [...]struct {
		count *int64
		rate  *float64
	}{
		{row.InputTokens, price.Input}, {row.OutputTokens, price.Output},
		{row.CacheReadTokens, price.CacheRead}, {row.CacheWriteTokens, price.CacheWrite},
	} {
		count := value(part.count)
		if count == 0 {
			continue
		}
		if count < 0 || part.rate == nil {
			return 0, false
		}
		cost += float64(count) / unitsPerRate * *part.rate
	}
	return cost, true
}

func catalogProviderForHost(host string) string {
	switch host {
	case "api.openai.com":
		return "openai"
	case "api.anthropic.com":
		return "anthropic"
	default:
		return ""
	}
}

type contextPrice struct {
	config.ModelPrice
	InputThreshold          float64 `json:"inputThreshold"`
	InputThresholdInclusive bool    `json:"inputThresholdInclusive"`
}

type tieredPrice struct {
	config.ModelPrice
	LongContext *contextPrice `json:"longContext"`
}

type catalogEntry struct {
	tieredPrice
	TimeBased *struct {
		OffPeakMultiplier float64 `json:"offPeakMultiplier"`
		PeakWindows       []struct {
			Weekdays    []time.Weekday `json:"weekdays"`
			StartMinute int            `json:"startMinute"`
			EndMinute   int            `json:"endMinute"`
		} `json:"peakWindows"`
		EffectiveRates []struct {
			tieredPrice
			EffectiveFrom int64 `json:"effectiveFrom"`
		} `json:"effectiveRates"`
	} `json:"timeBased"`
}

// Parse the same embedded asset that standalone installs provide to importers.
// The Go recorder never depends on access to that installed runtime directory.
var priceCatalog = sync.OnceValue(func() map[string]map[string]*catalogEntry {
	var file struct {
		Providers map[string]map[string]*catalogEntry `json:"providers"`
	}
	if err := json.Unmarshal(tandem.RuntimeHistoryPrices, &file); err != nil {
		slog.Error("model price catalog could not be read", "error", err)
		return nil
	}
	return file.Providers
})

var datedSnapshot = regexp.MustCompile(`-[0-9]{8}$`)

func catalogPrice(provider, model string) *catalogEntry {
	models := priceCatalog()[provider]
	if rates := models[model]; rates != nil {
		return rates
	}
	return models[datedSnapshot.ReplaceAllString(model, "")]
}

// Match the history importers' catalog rules for context tiers and off-peak
// pricing. All calendar decisions use the time the call started, in UTC.
func (price *catalogEntry) rates(started time.Time, prompt float64) (*config.ModelPrice, float64) {
	selected, multiplier := &price.tieredPrice, 1.0
	if schedule := price.TimeBased; schedule != nil {
		at, since := started.UnixMilli(), int64(math.MinInt64)
		for i := range schedule.EffectiveRates {
			dated := &schedule.EffectiveRates[i]
			if dated.EffectiveFrom <= at && dated.EffectiveFrom > since {
				selected, since = &dated.tieredPrice, dated.EffectiveFrom
			}
		}
		utc := started.UTC()
		minute, weekday := utc.Hour()*60+utc.Minute(), utc.Weekday()
		multiplier = schedule.OffPeakMultiplier
		for _, window := range schedule.PeakWindows {
			if window.StartMinute <= minute && minute < window.EndMinute && slices.Contains(window.Weekdays, weekday) {
				multiplier = 1
				break
			}
		}
	}
	if tier := selected.LongContext; tier != nil && (prompt > tier.InputThreshold ||
		(tier.InputThresholdInclusive && prompt == tier.InputThreshold)) {
		return &tier.ModelPrice, multiplier
	}
	return &selected.ModelPrice, multiplier
}
