package timeseries

import "testing"

func TestChannelsTitle(t *testing.T) {
	tests := []struct {
		name, pkg, source, want string
	}{
		{"zarr", "N:package:1", "timeseries-zarr",
			"Channels - N:package:1 (source: timeseries-zarr)"},
		{"legacy", "N:package:1", "timeseries",
			"Channels - N:package:1 (source: timeseries)"},
		{"old agent", "N:package:1", "", "Channels - N:package:1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := channelsTitle(tt.pkg, tt.source); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestChannelKind(t *testing.T) {
	for in, want := range map[string]string{
		"":           "continuous",
		"continuous": "continuous",
		"event":      "event",
	} {
		if got := channelKind(in); got != want {
			t.Errorf("channelKind(%q) = %q, want %q", in, got, want)
		}
	}
}
