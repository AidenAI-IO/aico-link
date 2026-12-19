package devicecli

import "testing"

func TestLookOptionsRejectInvalidRegions(t *testing.T) {
	for _, args := range [][]string{
		{"--region", "0", "0", "1001", "1000"},
		{"--region", "0", "0", "0", "1000"},
		{"--region", "500", "0", "100", "1000"},
		{"--region", "1.5", "0", "2.4", "1000"},
		{"--region", "0", "0", "500"},
	} {
		if _, err := Calls(append([]string{"look"}, args...)); err == nil {
			t.Errorf("accepted invalid options: %v", args)
		}
	}
}

func TestLookOptionsSaveOnlyWhenRequested(t *testing.T) {
	for _, tc := range []struct {
		args []string
		save bool
		dir  string
	}{
		{nil, false, "/tmp"},
		{[]string{"--region", "0", "0", "500", "500"}, false, "/tmp"},
		{[]string{"--save"}, true, "/tmp"},
		{[]string{"--dir", "/data"}, true, "/data"},
	} {
		opts, err := ParseLookOptions(tc.args)
		if err != nil || opts.Save != tc.save || opts.Dir != tc.dir {
			t.Errorf("%v parsed to %+v, err=%v", tc.args, opts, err)
		}
	}
}
