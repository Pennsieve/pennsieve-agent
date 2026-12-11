package timeseries

import (
	"reflect"
	"testing"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
)

func TestDefaultFileName(t *testing.T) {
	tests := []struct {
		name, channel, want string
	}{
		{"long id", "N:channel:1234-abcd-5678", "bcd-5678_10_20.csv"},
		{"exactly 8", "12345678", "12345678_10_20.csv"},
		{"short id", "raw-3", "raw-3_10_20.csv"},
		{"empty id", "", "_10_20.csv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := defaultFileName(tt.channel, "10", "20")
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseWindow(t *testing.T) {
	tests := []struct {
		name       string
		start, end string
		relative   bool
		wantStart  int64
		wantEnd    int64
		wantErr    bool
	}{
		{"absolute", "1710425700000000", "1710425710000000", false,
			1710425700000000, 1710425710000000, false},
		{"absolute negative", "-5", "7", false, -5, 7, false},
		{"absolute fraction", "1.5", "7", false, 0, 0, true},
		{"absolute text", "abc", "7", false, 0, 0, true},
		{"absolute bad end", "1", "", false, 0, 0, true},
		{"relative seconds", "1.5", "10", true, 1500000, 10000000, false},
		{"relative rounds", "0.0000004", "0.0000006", true, 0, 1, false},
		{"relative negative", "-2", "2", true, -2000000, 2000000, false},
		{"relative text", "x", "1", true, 0, 0, true},
		{"relative nan", "NaN", "1", true, 0, 0, true},
		{"relative inf", "1", "+Inf", true, 0, 0, true},
		{"relative too big", "1e20", "1", true, 0, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, e, err := parseWindow(tt.start, tt.end, tt.relative)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if s != tt.wantStart || e != tt.wantEnd {
				t.Errorf("got (%d, %d), want (%d, %d)",
					s, e, tt.wantStart, tt.wantEnd)
			}
		})
	}
}

func TestSampleRate(t *testing.T) {
	if got := sampleRate(0.1, 0.1); got != 0.1 {
		t.Errorf("rate_hz should win, got %v", got)
	}
	// 1/3 Hz does not survive float32.
	if got := sampleRate(1.0/3.0, float32(1.0/3.0)); got != 1.0/3.0 {
		t.Errorf("exact rate_hz lost, got %v", got)
	}
	if got := sampleRate(0, 250); got != 250 {
		t.Errorf("rate should be the fallback, got %v", got)
	}
}

func TestCSVHeader(t *testing.T) {
	ch := &api.GetTimeseriesRangeResponse_ChannelInfo{
		Name: "raw-0", Unit: "uV", Rate: 250,
	}
	want := []string{"raw-0", "250Hz - uV"}
	if got := csvHeader(ch); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	ch.RateHz = 0.1
	ch.Rate = 0.1
	want = []string{"raw-0", "0.1Hz - uV"}
	if got := csvHeader(ch); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestCSVRows(t *testing.T) {
	tests := []struct {
		name   string
		start  uint64
		rateHz float64
		rate   float32
		data   []float32
		want   [][]string
	}{
		{"rate_hz", 1000, 1000, 0, []float32{1, 2.5, -3},
			[][]string{{"1000", "1"}, {"2000", "2.5"}, {"3000", "-3"}}},
		{"float rate fallback", 0, 0, 500, []float32{1, 2},
			[][]string{{"0", "1"}, {"2000", "2"}}},
		{"exact rate_hz wins", 0, 3, 2.9999998, []float32{0, 0},
			[][]string{{"0", "0"}, {"333333.3333333333", "0"}}},
		{"no rate", 7, 0, 0, []float32{1, 2},
			[][]string{{"7", "1"}, {"7", "2"}}},
		{"empty", 7, 1, 1, nil, [][]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := csvRows(tt.start, tt.rateHz, tt.rate, tt.data)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
