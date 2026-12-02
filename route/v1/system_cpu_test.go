package v1

import (
	"reflect"
	"testing"
)

func TestCPUPayloadCarriesPerCore(t *testing.T) {
	got := CPUPayload(12.5, []float64{10, 15}, 2, 40, nil, 3000, "intel")
	if !reflect.DeepEqual(got["per_core"], []float64{10, 15}) {
		t.Fatalf("per_core = %v", got["per_core"])
	}
	if got["percent"] != 12.5 || got["num"] != 2 || got["model"] != "intel" {
		t.Fatalf("other fields lost: %v", got)
	}
}

func TestCPUPayloadOmitsPerCoreWhenUnknown(t *testing.T) {
	if _, ok := CPUPayload(1, nil, 2, 0, nil, 0, "arm")["per_core"]; ok {
		t.Fatal("per_core must be omitted when the measure failed")
	}
}
