package podmancmd

import "testing"

func TestLockRefusesASecondRun(t *testing.T) {
	path := t.TempDir() + "/lock"
	unlock, err := lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock(path); err == nil {
		t.Error("a second run starts beside the first")
	}
	unlock()
	if unlock, err = lock(path); err != nil {
		t.Fatal(err)
	}
	unlock()
}
