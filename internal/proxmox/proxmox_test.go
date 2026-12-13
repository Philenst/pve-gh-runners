package proxmox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFlexInt(t *testing.T) {
	var r []Resource
	err := json.Unmarshal([]byte(`[{"vmid":"101","template":true,"uptime":12.0},{"vmid":102,"template":0},{"vmid":103,"template":""}]`), &r)
	if err != nil {
		t.Fatal(err)
	}
	if r[0].RawVMID != 101 || r[0].Template != 1 || r[0].Uptime != 12 || r[1].Template != 0 || r[2].Template != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestSizes(t *testing.T) {
	cases := map[string]int64{"8G": 8 << 30, "512M": 512 << 20, "1T": 1 << 40, "10": 10, "1.5G": 3 << 29}
	for in, want := range cases {
		if got, ok := ParseSize(in); !ok || got != want {
			t.Errorf("ParseSize(%q) = %d, want %d", in, got, want)
		}
	}
	if got, ok := DiskSize("local-lvm:base-9000-disk-0/vm-101-disk-0,size=16G"); !ok || got != 16<<30 {
		t.Errorf("DiskSize = %d", got)
	}
}

func TestErrorFromStatusLineAndDeleteQuery(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "PVEAPIToken=u@pve!t=sec" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		if r.Method == http.MethodDelete {
			gotQuery = r.URL.RawQuery
			w.Write([]byte(`{"data":"UPID:pve1:00000001:00000001:00000001:vzdestroy:101:u@pve!t:"}`))
			return
		}
		// PVE puts the reason into the HTTP status line.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(500)
		w.Write([]byte(`{"data":null}`))
	}))
	defer srv.Close()
	c, _ := New(Options{URL: srv.URL, TokenID: "u@pve!t", TokenSecret: "sec"})
	_, err := c.CloneLXC(context.Background(), "pve1", 9000, 101, nil)
	if err == nil {
		t.Fatal("want error")
	}
	upid, err := c.DeleteLXC(context.Background(), "pve1", 101)
	if err != nil || NodeFromUPID(upid) != "pve1" {
		t.Fatalf("delete: %v %q", err, upid)
	}
	if gotQuery != "destroy-unreferenced-disks=1&purge=1" {
		t.Fatalf("DELETE params must be in the query string, got %q", gotQuery)
	}
}

// Some PVE versions send "prefix" as a string (seen in the field).
func TestLXCAddressesStringPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/lxc/123/interfaces") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Write([]byte(`{"data":[
			{"name":"lo","hwaddr":"00:00:00:00:00:00","inet":"127.0.0.1/8",
			 "ip-addresses":[{"ip-address":"127.0.0.1","ip-address-type":"inet","prefix":"8"}]},
			{"name":"eth0","hwaddr":"bc:24:11:00:00:01","inet":"10.50.0.175/24","inet6":"fe80::1/64",
			 "ip-addresses":[{"ip-address":"10.50.0.175","ip-address-type":"inet","prefix":"24"},
			                 {"ip-address":"fe80::1","ip-address-type":"inet6","prefix":64}]}]}`))
	}))
	defer srv.Close()
	c, _ := New(Options{URL: srv.URL, TokenID: "u@pve!t", TokenSecret: "sec"})
	addrs, err := c.LXCAddresses(context.Background(), "pve", 123)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range addrs {
		if a == "127.0.0.1" {
			t.Fatal("loopback included")
		}
		found = found || a == "10.50.0.175"
	}
	if !found {
		t.Fatalf("addresses: %v", addrs)
	}
}
