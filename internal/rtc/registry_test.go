package rtc

import "testing"

func TestRegistryDedupRedeliveredOffer(t *testing.T) {
	r := NewPeerRegistry()
	// A relay set redelivers the same ephemeral offer twice.
	rec1, isNew1 := r.TrackOffer("phone-1", 5, "ufragA")
	if !isNew1 {
		t.Fatal("first offer not new")
	}
	rec2, isNew2 := r.TrackOffer("phone-1", 5, "ufragA")
	if isNew2 {
		t.Fatal("redelivered offer treated as new")
	}
	if rec1 != rec2 {
		t.Fatal("redelivery did not return the same record")
	}

	// A fresh generation (new ICE) supersedes the old record.
	rec3, isNew3 := r.TrackOffer("phone-1", 6, "ufragB")
	if !isNew3 {
		t.Fatal("new generation treated as redelivery")
	}
	if rec3.Gen != 6 || rec3.Ufrag != "ufragB" {
		t.Fatalf("superseded record = %+v", rec3)
	}
}

func TestRegistryStaleOfferGuard(t *testing.T) {
	r := NewPeerRegistry()
	r.TrackOffer("phone-1", 3, "ufragA")

	// The answer must pair the tracked offer's generation + ufrag.
	if !r.MatchAnswer("phone-1", 3, "ufragA") {
		t.Fatal("matching answer rejected")
	}
	// A relay-redelivered STALE answer (old generation) is rejected.
	if r.MatchAnswer("phone-1", 2, "ufragA") {
		t.Fatal("stale generation accepted")
	}
	// A mismatched ufrag (offer with fresh ICE) is rejected.
	if r.MatchAnswer("phone-1", 3, "ufragDIFFERENT") {
		t.Fatal("ufrag mismatch accepted")
	}
	// An unknown peer is rejected.
	if r.MatchAnswer("stranger", 3, "ufragA") {
		t.Fatal("unknown peer accepted")
	}
}

func TestRegistryExpire(t *testing.T) {
	r := NewPeerRegistry()
	r.TrackOffer("phone-1", 1, "u")
	if r.Get("phone-1") == nil {
		t.Fatal("offer not tracked")
	}
	// Expire everything in the past.
	before := r.Get("phone-1").At.Add(1)
	r.Expire(before)
	if r.Get("phone-1") != nil {
		t.Fatal("expired offer still tracked")
	}
	if r.MatchAnswer("phone-1", 1, "u") {
		t.Fatal("expired offer matched")
	}
}
