package drivers_test

import (
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

func hourlyCappedDropletSpec() interfaces.ResourceSpec {
	return interfaces.ResourceSpec{Name: "host", Type: "infra.droplet", Config: map[string]any{
		"size": "s-8vcpu-16gb", "region": "nyc3", "max_monthly_usd": 96, "max_hourly_usd": 0.14286,
	}}
}

func hourlyCappedDropletSize(hourly float64) godo.Size {
	return godo.Size{Slug: "s-8vcpu-16gb", Regions: []string{"nyc3"}, Available: true, PriceMonthly: 96, PriceHourly: hourly}
}

func TestDropletPricing_ExplicitHourlyCapBeforeMutation(t *testing.T) {
	t.Run("exact_boundary", func(t *testing.T) {
		log := &callLog{}
		sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(0.14286)}, log: log}
		droplets := newRecordingDropletsClient().withCallLog(log)
		d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
		if _, err := d.Create(t.Context(), hourlyCappedDropletSpec()); err != nil {
			t.Fatal(err)
		}
		if !droplets.createCalled || !slices.Equal(log.events, []string{"Sizes.List", "Droplets.Create"}) || droplets.createReq.Size != "s-8vcpu-16gb" || droplets.createReq.Region != "nyc3" {
			t.Fatal("exact boundary control did not create the requested synthetic droplet")
		}
	})
	for _, operation := range []string{"diff", "create", "replace"} {
		t.Run("over_cap/"+operation, func(t *testing.T) {
			log := &callLog{}
			sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(math.Nextafter(0.14286, math.Inf(1)))}, log: log}
			droplets := newRecordingDropletsClient().withCallLog(log)
			droplets.getResponse = &godo.Droplet{ID: 100, VolumeIDs: []string{"vol-a"}}
			sa := newRecordingStorageActionsClient().withCallLog(log)
			d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes, sa, newRecordingActionsClient().withCallLog(log))
			var err error
			switch operation {
			case "diff":
				_, err = d.Diff(t.Context(), hourlyCappedDropletSpec(), nil)
			case "create":
				_, err = d.Create(t.Context(), hourlyCappedDropletSpec())
			case "replace":
				_, err = d.Replace(t.Context(), interfaces.ResourceRef{Name: "host", ProviderID: "100"}, hourlyCappedDropletSpec())
			}
			if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || droplets.deleteCalled || len(sa.detachCalls) != 0 || !slices.Equal(log.events, []string{"Sizes.List"}) {
				t.Fatal("hourly cap failed to refuse before synthetic driver mutation")
			}
		})
	}
	t.Run("recheck_after_plan", func(t *testing.T) {
		log := &callLog{}
		sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(0.14286)}, log: log}
		droplets := newRecordingDropletsClient().withCallLog(log)
		d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
		if _, err := d.Diff(t.Context(), hourlyCappedDropletSpec(), nil); err != nil {
			t.Fatal(err)
		}
		sizes.sizes[0].PriceHourly = math.Nextafter(0.14286, math.Inf(1))
		_, err := d.Create(t.Context(), hourlyCappedDropletSpec())
		if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || !slices.Equal(log.events, []string{"Sizes.List", "Sizes.List"}) {
			t.Fatal("fresh hourly cap failed to refuse before synthetic create")
		}
	})
	for _, bad := range []struct {
		name  string
		price float64
	}{
		{"zero", 0}, {"negative", -1}, {"nan", math.NaN()}, {"infinity", math.Inf(1)},
	} {
		t.Run("invalid_hourly_quote/"+bad.name, func(t *testing.T) {
			log := &callLog{}
			sizes := &pricingSizesClient{sizes: []godo.Size{hourlyCappedDropletSize(bad.price)}, log: log}
			droplets := newRecordingDropletsClient().withCallLog(log)
			d := drivers.NewDropletDriverWithClient(droplets, "nyc3", sizes)
			_, err := d.Create(t.Context(), hourlyCappedDropletSpec())
			if !errors.Is(err, interfaces.ErrValidation) || droplets.createCalled || !slices.Equal(log.events, []string{"Sizes.List"}) {
				t.Fatal("invalid hourly quote failed to refuse before synthetic create")
			}
		})
	}
}
