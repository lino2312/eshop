package config

import (
	"testing"
	"time"
)

func TestPhoneModel(t *testing.T) {
	cases := map[string]string{
		"iphone_18_pro_max":                  "iphone18promax",
		"iPhone 18 Pro Max 256GB 銀色":         "iphone18promax",
		"iphone_17":                          "iphone17",
		"iphone_17_pro":                      "iphone17pro",
		"iphone_17_promax_and_airpods_pro_3": "",
		"HONOR Earbuds":                      "",
	}
	for in, want := range cases {
		if got := PhoneModel(in); got != want {
			t.Errorf("PhoneModel(%q) = %q, want %q", in, got, want)
		}
	}
	if DWKey("IP18_promaxscol") != "IP18__promaxscol" {
		t.Error("DWKey")
	}
}

func TestParseCheck10(t *testing.T) {
	ok := map[string]float64{"": Check10Seconds, " 5 ": 5, "0": 0, "3.5": 3.5}
	for in, want := range ok {
		if got, good := ParseCheck10(in); !good || got != want {
			t.Errorf("ParseCheck10(%q) = %v,%v want %v", in, got, good, want)
		}
	}
	for _, in := range []string{"abc", "-1", "NaN", "1e9"} {
		if _, good := ParseCheck10(in); good {
			t.Errorf("ParseCheck10(%q) should fail", in)
		}
	}
	if CheckPeriod(7) != 700*time.Millisecond || CheckPeriod(0) != 0 {
		t.Error("CheckPeriod")
	}
}
