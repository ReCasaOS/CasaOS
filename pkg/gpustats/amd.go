package gpustats

import (
	"os"
	"path/filepath"
)

// readAMD fills c from <pciDir>/<c.Address>: state asleep, ok or unreadable.
// Power is never read: on integrated graphics the driver's figure includes the processor.
func readAMD(pciDir string, c *Card) {
	dir := filepath.Join(pciDir, c.Address)
	if link, err := os.Readlink(filepath.Join(dir, "driver")); err != nil || filepath.Base(link) != "amdgpu" {
		c.State = StateUnreadable
		return
	}
	// read the status first: opening a sensor file would wake a sleeping card
	if st := readTrim(filepath.Join(dir, "power", "runtime_status")); st != "" && st != "active" && st != "unsupported" {
		c.State = StateAsleep
		return
	}
	if c.Load = num(readTrim(filepath.Join(dir, "gpu_busy_percent")), 1); c.Load == nil {
		c.State = StateUnreadable
		return
	}
	c.State = StateOK
	c.MemoryUsed = num(readTrim(filepath.Join(dir, "mem_info_vram_used")), 1)
	c.MemoryTotal = num(readTrim(filepath.Join(dir, "mem_info_vram_total")), 1)
	c.Temperature = readTemp(dir)
}

// readTemp is the first readable hwmon*/temp1_input under dir, in °C; nil when there is none.
func readTemp(dir string) *float64 {
	temps, _ := filepath.Glob(filepath.Join(dir, "hwmon", "hwmon*", "temp1_input"))
	for _, t := range temps {
		if v := num(readTrim(t), 1); v != nil {
			*v /= 1000 // millidegrees; dividing (not * 0.001) keeps the value exact
			return v
		}
	}
	return nil
}
