package daemon

import "testing"

// C-3 (agent side): the upgrade single-flight guard admits exactly one
// caller and frees the slot when it finishes, so concurrent upgrades
// can never share the .prev backup / pending marker.
func TestUpgradeSingleFlightGuard(t *testing.T) {
	dl := NewDialer(DialerConfig{})
	if !dl.beginUpgrade() {
		t.Fatal("first beginUpgrade should succeed")
	}
	if dl.beginUpgrade() {
		t.Fatal("second beginUpgrade must be refused while one is in flight")
	}
	dl.endUpgrade()
	if !dl.beginUpgrade() {
		t.Fatal("beginUpgrade should succeed again after endUpgrade")
	}
	dl.endUpgrade()
}
