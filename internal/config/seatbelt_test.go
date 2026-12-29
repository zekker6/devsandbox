package config

import "testing"

func TestSeatbeltConfig_DefaultsToOff(t *testing.T) {
	cfg := DefaultConfig().Sandbox.Seatbelt
	if cfg.IsLocalBindingAllowed() || cfg.IsTrustdAllowed() {
		t.Fatalf("a Seatbelt opt-in is on by default: %+v", cfg)
	}
}

func TestMergeConfigs_Seatbelt(t *testing.T) {
	on, off := true, false
	base := DefaultConfig()
	base.Sandbox.Seatbelt.AllowTrustd = &on
	overlay := &Config{Sandbox: SandboxConfig{Seatbelt: SeatbeltConfig{AllowLocalBinding: &on, AllowTrustd: &off}}}

	result := mergeConfigs(base, overlay).Sandbox.Seatbelt
	if !result.IsLocalBindingAllowed() {
		t.Error("overlay did not turn local binding on")
	}
	if result.IsTrustdAllowed() {
		t.Error("overlay did not turn the trust service off")
	}
	if kept := mergeConfigs(base, &Config{}).Sandbox.Seatbelt; !kept.IsTrustdAllowed() {
		t.Error("an overlay without the key changed the base value")
	}
}
