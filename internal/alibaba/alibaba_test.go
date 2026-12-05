package alibaba

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestSignatureVector is the V3 signature spec's own example ("Verify your
// signature implementation").
func TestSignatureVector(t *testing.T) {
	sr := signedRequest{Method: "POST", Path: "/",
		Query: url.Values{"ImageId": {"win2019_1809_x64_dtc_zh-cn_40G_alibase_20230811.vhd"}, "RegionId": {"cn-shanghai"}},
		Headers: map[string]string{
			"host":                  "ecs.cn-shanghai.aliyuncs.com",
			"x-acs-action":          "RunInstances",
			"x-acs-version":         "2014-05-26",
			"x-acs-date":            "2023-10-26T10:22:32Z",
			"x-acs-signature-nonce": "3156853299f313e23d1673dc12e1703d",
			"x-acs-content-sha256":  EmptyHash,
		}, Payload: EmptyHash}
	if h := hexSHA256([]byte(sr.canonical())); h != "7ea06492da5221eba5297e897ce16e55f964061054b7695beedaac1145b1e259" {
		t.Errorf("canonical request hash %s\n%s", h, sr.canonical())
	}
	if s := sr.signature("YourAccessKeySecret"); s != "06563a9e1b43f5dfe96b81484da74bceab24a1d853912eee15083a6f0f3283c0" {
		t.Errorf("signature %s", s)
	}
	a := sr.authorization("YourAccessKeyId", "YourAccessKeySecret")
	want := "ACS3-HMAC-SHA256 Credential=YourAccessKeyId,SignedHeaders=host;x-acs-action;x-acs-content-sha256;x-acs-date;x-acs-signature-nonce;x-acs-version,Signature=06563a9e1b43f5dfe96b81484da74bceab24a1d853912eee15083a6f0f3283c0"
	if a != want {
		t.Errorf("authorization %s", a)
	}
}

func TestPercentEncode(t *testing.T) {
	if got := percentEncode("a b*c~d/e"); got != "a%20b%2Ac~d%2Fe" {
		t.Errorf("%s", got)
	}
}

const seatJSON = `{"Success":true,"Code":"200","Message":"ok","Data":{"Total":2,"PageNo":1,"PageSize":50,"Items":[
 {"SeatId":"seat_a","SpecType":"standard","Status":"STOP","EquityList":[{"EquityType":"CREDITS","CycleStartTime":1790000000000,"CycleEndTime":1792600000000,"CycleTotalValue":100,"CycleSurplusValue":0}]},
 {"SeatId":"seat_b","SpecType":"pro","Status":"NORMAL","AssignedStatus":"ASSIGNED","EquityList":[{"EquityType":"CREDITS","CycleStartTime":1790000000000,"CycleEndTime":1792600000000,"CycleTotalValue":100,"CycleSurplusValue":40}]}]}}`

func TestSeatDetails(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Write([]byte(seatJSON))
	}))
	defer srv.Close()
	c := Client{Endpoint: srv.URL, KeyID: "LTAIfakeid", Secret: "fake-secret-value",
		Now: func() time.Time { return time.Unix(1790000000, 0) }, Nonce: func() string { return "n1" }}
	seats, err := c.SeatDetails(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "GET" || got.URL.Path != "/tokenplan/subscription/seat-detail" ||
		got.URL.Query().Get("PageSize") != "50" || got.Header.Get("x-acs-action") != "GetSubscriptionSeatDetails" ||
		got.Header.Get("x-acs-version") != "2026-02-10" || got.Header.Get("x-acs-date") != "2026-09-21T14:13:20Z" {
		t.Errorf("request %s %s %v", got.Method, got.URL, got.Header)
	}
	auth := got.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "ACS3-HMAC-SHA256 Credential=LTAIfakeid,SignedHeaders=host;x-acs-action;") ||
		strings.Contains(auth, "fake-secret") {
		t.Errorf("auth %s", auth)
	}
	if len(seats) != 2 {
		t.Fatalf("seats %d", len(seats))
	}
	s, e, ok := PickSeat(seats, "")
	if !ok || s.SeatID != "seat_b" || *e.Surplus != 40 || e.CycleEnd != 1792600000000 {
		t.Errorf("pick %+v %+v", s, e)
	}
	if s, _, _ := PickSeat(seats, "seat_a"); s.SeatID != "seat_a" {
		t.Errorf("named seat %s", s.SeatID)
	}
	if d := Describe(seats); d != "2 seats, 2 with a Credits cycle" {
		t.Errorf("describe %s", d)
	}
}

func TestSeatDetailsRefused(t *testing.T) {
	versions := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		versions = append(versions, r.Header.Get("x-acs-version"))
		if r.Header.Get("x-acs-version") == "2026-02-10" {
			w.WriteHeader(404)
			w.Write([]byte(`{"Code":"InvalidAction.NotFound","Message":"not found"}`))
			return
		}
		w.WriteHeader(403)
		w.Write([]byte(`{"RequestId":"r","Code":"NotAuthorized","Message":"You are not authorized to do this operation."}`))
	}))
	defer srv.Close()
	_, err := Client{Endpoint: srv.URL, KeyID: "LTAIfakeid", Secret: "fake-secret-value"}.SeatDetails(context.Background())
	var api *APIError
	if !errors.As(err, &api) || api.Code != "NotAuthorized" || strings.Contains(err.Error(), "fake-secret") {
		t.Fatalf("err %v", err)
	}
	if len(versions) != 2 || versions[1] != "2023-09-30" {
		t.Errorf("versions %v", versions)
	}
	if _, err := (Client{}).SeatDetails(context.Background()); err == nil {
		t.Error("no key must fail")
	}
}
