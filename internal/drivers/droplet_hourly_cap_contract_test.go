package drivers_test

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

func TestDropletPricing_HourlyCapContract(t *testing.T) {
	t.Run("hourly_only", func(t *testing.T) {
		log := &callLog{}
		size := hourlyCappedDropletSize(0.14286)
		// An absent uncapped monthly price must not invalidate an hourly quote.
		size.PriceMonthly = 0
		sizes := &pricingSizesClient{sizes: []godo.Size{size}, log: log}
		spec := hourlyCappedDropletSpec()
		delete(spec.Config, "max_monthly_usd")
		droplets := newRecordingDropletsClient().withCallLog(log)
		d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
		out, err := d.Create(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		q, ok := out.Outputs["price_quote"].(*drivers.DropletPriceQuote)
		if !ok || q.HourlyUSD != 0.14286 || q.MaxHourlyUSD != 0.14286 || q.MonthlyUSD != 0 || q.MaxMonthlyUSD != 0 || !slices.Equal(log.events, []string{"Sizes.List", "Droplets.Create"}) {
			t.Fatal("hourly-only quote or create did not match")
		}
		b, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if _, ok := wire["monthly_usd"]; ok {
			t.Fatal("uncapped monthly price was disclosed as a quote")
		}
		if _, ok := wire["max_monthly_usd"]; ok {
			t.Fatal("uncapped monthly limit was disclosed as a quote")
		}
	})
	t.Run("monthly_only_legacy", func(t *testing.T) {
		log := &callLog{}
		size := hourlyCappedDropletSize(math.NaN())
		sizes := &pricingSizesClient{sizes: []godo.Size{size}, log: log}
		spec := hourlyCappedDropletSpec()
		delete(spec.Config, "max_hourly_usd")
		q, err := drivers.QuoteDropletPrice(t.Context(), sizes, spec)
		if err != nil || q == nil || q.MonthlyUSD != 96 || q.MaxMonthlyUSD != 96 || !slices.Equal(log.events, []string{"Sizes.List"}) {
			t.Fatal("legacy monthly quote was affected by an irrelevant hourly field")
		}
		b, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if len(wire) != 6 {
			t.Fatal("legacy monthly quote shape changed")
		}
		if _, ok := wire["hourly_usd"]; ok {
			t.Fatal("hourly quote unexpectedly added to legacy monthly wire shape")
		}
		if _, ok := wire["max_hourly_usd"]; ok {
			t.Fatal("hourly cap unexpectedly added to legacy monthly wire shape")
		}
	})
	t.Run("combined_quote", func(t *testing.T) {
		sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(0.14286)}}
		q, err := drivers.QuoteDropletPrice(t.Context(), sizes, hourlyCappedDropletSpec())
		if err != nil || q == nil || q.MonthlyUSD != 96 || q.MaxMonthlyUSD != 96 || q.HourlyUSD != 0.14286 || q.MaxHourlyUSD != 0.14286 || q.CheckedAt.IsZero() || q.Source != "digitalocean.sizes" || q.SizeSlug != "s-8vcpu-16gb" || q.Region != "nyc3" {
			t.Fatal("combined quote did not establish both independent price observations")
		}
	})
	for _, bad := range []struct {
		name  string
		value any
	}{
		{"nil", nil},
		{"zero", 0},
		{"negative", -1},
		{"nan", math.NaN()},
		{"infinity", math.Inf(1)},
		{"string", "0.14286"},
		{"boolean", true},
		{"malformed_number", json.Number("1/2")},
	} {
		t.Run("invalid_cap/"+bad.name, func(t *testing.T) {
			log := &callLog{}
			sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(0.14286)}, log: log}
			droplets := newRecordingDropletsClient().withCallLog(log)
			d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
			spec := hourlyCappedDropletSpec()
			spec.Config["max_hourly_usd"] = bad.value
			_, err := d.Create(t.Context(), spec)
			if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || sizes.calls != 0 || len(log.events) != 0 {
				t.Fatal("invalid hourly cap reached provider")
			}
		})
	}
	t.Run("exact_decimal_not_rounded_up", func(t *testing.T) {
		log := &callLog{}
		sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(0.14286)}, log: log}
		droplets := newRecordingDropletsClient().withCallLog(log)
		d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
		spec := hourlyCappedDropletSpec()
		spec.Config["max_hourly_usd"] = json.Number("0.142859999999999999")
		_, err := d.Create(t.Context(), spec)
		if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || !slices.Equal(log.events, []string{"Sizes.List"}) {
			t.Fatal("decimal cap rounded upward to allow creation")
		}
	})
	t.Run("hourly_only_requires_live_client", func(t *testing.T) {
		spec := hourlyCappedDropletSpec()
		delete(spec.Config, "max_monthly_usd")
		log := &callLog{}
		droplets := newRecordingDropletsClient().withCallLog(log)
		d := drivers.NewDropletDriverWithClient(droplets, "nyc3")
		_, err := d.Create(t.Context(), spec)
		if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || len(log.events) != 0 {
			t.Fatal("hourly-only cap bypassed live pricing")
		}
	})
	t.Run("monthly_still_enforced_with_hourly", func(t *testing.T) {
		log := &callLog{}
		size := hourlyCappedDropletSize(0.14286)
		size.PriceMonthly = math.Nextafter(96, math.Inf(1))
		sizes := &pricingSizesClient{sizes: []godo.Size{size}, log: log}
		droplets := newRecordingDropletsClient().withCallLog(log)
		d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
		_, err := d.Create(t.Context(), hourlyCappedDropletSpec())
		if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || !slices.Equal(log.events, []string{"Sizes.List"}) {
			t.Fatal("hourly cap bypassed independent monthly cap")
		}
	})
}
