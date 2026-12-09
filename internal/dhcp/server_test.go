package dhcp

import "testing"

func admitAll(t *testing.T, f inFlight, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if !f.admit() {
			t.Fatalf("request %d of %d was not admitted", i+1, n)
		}
	}
}

func TestRequestsBeyondTheBoundAreNotAdmitted(t *testing.T) {
	f := newInFlight(3)
	admitAll(t, f, 3)

	if f.admit() {
		t.Error("a fourth request was admitted while three were in flight")
	}
}

func TestAFinishedRequestMakesRoomForAnother(t *testing.T) {
	f := newInFlight(3)
	admitAll(t, f, 3)

	f.done()

	if !f.admit() {
		t.Error("no request was admitted after one had finished")
	}
}
