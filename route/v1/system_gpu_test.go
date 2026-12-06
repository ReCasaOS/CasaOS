package v1

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/gpustats"
)

func TestAddGPUCarriesCardsAndLeavesOutWhatIsNotMeasured(t *testing.T) {
	orig := gpustats.Default
	t.Cleanup(func() { gpustats.Default = orig })
	svc := gpustats.New(gpustats.Config{
		PCIDir:       t.TempDir(),
		ReservedFile: filepath.Join(t.TempDir(), "none"),
		SMI: func(context.Context, string) ([]byte, error) {
			return []byte("0, 00000000:08:00.0, NVIDIA Test, 7, 100, 1000, 40, [N/A], 0, 0\n"), nil
		},
	})
	gpustats.Default = svc
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go svc.Run(ctx)
	for i := 0; i < 200 && len(svc.Latest()) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}

	data := map[string]interface{}{}
	AddGPU(data, "gpu")
	b, _ := json.Marshal(data)
	var got struct {
		GPU []map[string]interface{} `json:"gpu"`
	}
	if err := json.Unmarshal(b, &got); err != nil || len(got.GPU) != 1 {
		t.Fatalf("%s: %v", b, err)
	}
	if got.GPU[0]["state"] != "ok" || strings.Contains(string(b), "power") {
		t.Fatalf("%s", b)
	}
}

func TestAddGPUAddsNothingWithoutACard(t *testing.T) {
	orig := gpustats.Default
	t.Cleanup(func() { gpustats.Default = orig })
	for _, svc := range []*gpustats.Service{nil, gpustats.New(gpustats.Config{PCIDir: t.TempDir()})} {
		gpustats.Default = svc
		data := map[string]interface{}{}
		AddGPU(data, "gpu")
		if len(data) != 0 {
			t.Fatalf("got %v", data)
		}
	}
}
