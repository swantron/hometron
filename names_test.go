package main

import "testing"

func TestNamesRoundTrip(t *testing.T) {
	n := loadNames(t.TempDir())
	if err := n.Set("AA:BB:CC:DD:EE:FF", "Joe's phone", "Joe", true); err != nil {
		t.Fatal(err)
	}
	if err := n.Set("0:1:2:3:4:5", "Kitchen iPad", "Olivia", false); err != nil {
		t.Fatal(err)
	}
	if err := n.Set("not-a-mac", "x", "", false); err == nil {
		t.Fatal("expected a bad mac to fail")
	}
	v := n.View()
	if len(v.People) != 2 || v.People[0] != "Joe" || v.People[1] != "Olivia" {
		t.Fatalf("people = %v", v.People)
	}
	if v.Devices["aa:bb:cc:dd:ee:ff"].Name != "Joe's phone" || !v.Devices["aa:bb:cc:dd:ee:ff"].Home {
		t.Fatalf("device = %+v", v.Devices)
	}

	raw := NetScan{Hosts: []NetHost{{MAC: "aa:bb:cc:dd:ee:ff", Name: "android-1"}}, Gone: []NetHost{{MAC: "00:01:02:03:04:05"}}}
	got := n.Apply(raw)
	if got.Hosts[0].Label != "Joe's phone" || got.Hosts[0].Person != "Joe" || !got.Hosts[0].Home {
		t.Fatalf("applied = %+v", got.Hosts[0])
	}
	if raw.Hosts[0].Label != "" {
		t.Fatal("Apply mutated the stored scan")
	}
	if got.Gone[0].Person != "Olivia" || got.Gone[0].Home {
		t.Fatalf("gone = %+v", got.Gone[0])
	}

	if err := n.Set("aa:bb:cc:dd:ee:ff", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.View().Devices["aa:bb:cc:dd:ee:ff"]; ok {
		t.Fatal("clear should drop the device")
	}
	again := loadNames(n.path[:len(n.path)-len("/names.json")])
	if again.View().Devices["00:01:02:03:04:05"].Person != "Olivia" {
		t.Fatalf("reload = %+v", again.View())
	}
}
