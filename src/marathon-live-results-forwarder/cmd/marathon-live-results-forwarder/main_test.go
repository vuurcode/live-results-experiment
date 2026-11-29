package main

import (
	"net"
	"strings"
	"testing"
)

func TestAnotherPortIsTakenOnlyForTheDefaultAddress(t *testing.T) {
	taken, _, err := listen(t.Context(), "127.0.0.1:0", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	address := taken.Addr().String()

	if l, _, err := listen(t.Context(), address, false); err == nil {
		_ = l.Close()
		t.Error("an address the user chose was replaced")
	}
	l, other, err := listen(t.Context(), address, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	if _, old, _ := net.SplitHostPort(address); !other || host != "127.0.0.1" || port == old || port == "0" {
		t.Errorf("listening on %s", l.Addr())
	}
}

func TestTheInstructionsFitTheSituation(t *testing.T) {
	const link = "http://127.0.0.1:50080/?key=abc"
	opened := instructions(link, "forwarder.log", true, "windows")
	for _, want := range []string{"\n   " + link + "\n", "A page opens", "press Enter", "click Connect", "forwarder.log", documentation} {
		if !strings.Contains(opened, want) {
			t.Errorf("no %q in %s", want, opened)
		}
	}
	manual := instructions(link, "", false, "linux")
	for _, unwanted := range []string{"A page opens", "press Enter", "noted in"} {
		if strings.Contains(manual, unwanted) {
			t.Errorf("%q in %s", unwanted, manual)
		}
	}
}
