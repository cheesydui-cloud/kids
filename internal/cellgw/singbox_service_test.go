package cellgw

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Service-level exit path selection (v0.25.2): sing-box present →
// full protocol; missing → native fallback for ss/socks; missing +
// full-protocol link → explicit refusal naming sing-box.

func linkExitProfile(link string) ProfileConfig {
	p := DefaultProfile()
	p.Domain = "gw.example.com"
	p.GatewayIP = "198.51.100.10"
	p.ClientCIDRs = []string{"10.0.0.0/24"}
	p.ExitKind = ExitSingBox
	p.ExitNodeLink = link
	return p
}

func linkService(t *testing.T, link, singBoxPath string) *Service {
	t.Helper()
	dir := t.TempDir()
	prof := linkExitProfile(link)
	prof.CertFile = filepath.Join(dir, "cert.pem")
	prof.KeyFile = filepath.Join(dir, "key.pem")
	cfg := NodeConfig{
		WorkDir:     dir,
		SingBoxPath: singBoxPath,
		Profiles:    []ProfileConfig{prof},
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestBuildExitNativeFallbackWhenNoSingBox(t *testing.T) {
	link := "ss://YWVzLTI1Ni1nY206cHc@203.0.113.40:8388#x"
	svc := linkService(t, link, filepath.Join(t.TempDir(), "no-such-sing-box"))
	d, rt, err := svc.buildExit(context.Background())
	if err != nil {
		t.Fatalf("buildExit: %v", err)
	}
	if d == nil || d.Kind() != ExitSingBox {
		t.Fatalf("dialer = %v", d)
	}
	if rt.Mode != "native" || rt.SingBoxState != "native" || rt.Protocol != "ss" {
		t.Fatalf("runtime = %+v, want native/ss", rt)
	}
}

func TestBuildExitRefusesFullProtocolWithoutSingBox(t *testing.T) {
	link := "vless://11111111-2222-3333-4444-555555555555@203.0.113.41:443?security=reality&pbk=AAAA#x"
	svc := linkService(t, link, filepath.Join(t.TempDir(), "no-such-sing-box"))
	_, rt, err := svc.buildExit(context.Background())
	if err == nil {
		t.Fatal("vless+reality without sing-box must refuse, not degrade")
	}
	if !strings.Contains(err.Error(), "sing-box") {
		t.Fatalf("error must name the missing piece: %v", err)
	}
	if rt.SingBoxState != "not-installed" {
		t.Fatalf("runtime = %+v", rt)
	}
}

func TestBuildExitUsesSingBoxWhenPresent(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sing-box")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"sing-box version 1.12.0\"; exit 0; fi\nsleep 0.2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	link := "trojan://pw@203.0.113.42:443?sni=t.example.com#x"
	svc := linkService(t, link, bin)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, rt, err := svc.buildExit(ctx)
	if err != nil {
		t.Fatalf("buildExit: %v", err)
	}
	if d == nil {
		t.Fatal("no dialer")
	}
	if rt.Mode != "singbox" || rt.SingBoxState != "running" || rt.Version != "1.12.0" || rt.Protocol != "trojan" {
		t.Fatalf("runtime = %+v, want singbox/running/1.12.0/trojan", rt)
	}
}
