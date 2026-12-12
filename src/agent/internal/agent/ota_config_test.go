package agent

import "testing"

func TestOTAConfigValidate(t *testing.T) {
	for _, raw := range []string{"http://example.com", "https://", "https://user@example.com", "https://example.com?q=1", "https://example.com/#abc", "example.com"} {
		if (OTAConfig{GatewayURL: raw}).Validate() == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
