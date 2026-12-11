package timeseries

import (
	"reflect"
	"testing"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
)

func TestParseBound(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    *int64
		wantErr bool
	}{
		{"empty is open", "", nil, false},
		{"dash is open", "-", nil, false},
		{"number", "1710425700000000", i64(1710425700000000), false},
		{"negative", "-5", i64(-5), false},
		{"zero", "0", i64(0), false},
		{"fraction", "1.5", nil, true},
		{"text", "soon", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseBound("start_us", tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", deref(got), deref(tt.want))
			}
		})
	}
}

func i64(v int64) *int64 { return &v }

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestEventsFileName(t *testing.T) {
	tests := []struct {
		name, pkg, start, end, want string
	}{
		{"no window", "N:package:1234-5678", "", "", "234-5678_events.csv"},
		{"short id", "pkg", "", "", "pkg_events.csv"},
		{"window", "N:package:1234-5678", "10", "20",
			"234-5678_events_10_20.csv"},
		{"start only", "pkg", "10", "", "pkg_events_10_-.csv"},
		{"end only", "pkg", "-", "20", "pkg_events_-_20.csv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := eventsFileName(tt.pkg, tt.start, tt.end)
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWaveformsFileName(t *testing.T) {
	for in, want := range map[string]string{
		"events.csv":     "events_waveforms.csv",
		"out/spikes.csv": "out/spikes_waveforms.csv",
		"spikes":         "spikes_waveforms.csv",
		"a.csv.csv":      "a.csv_waveforms.csv",
	} {
		if got := waveformsFileName(in); got != want {
			t.Errorf("waveformsFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLabelName(t *testing.T) {
	names := []string{"u0", "", "u2"}
	tests := []struct {
		names []string
		label uint32
		want  string
	}{
		{names, 0, "u0"},
		{names, 2, "u2"},
		{names, 1, "1"}, // unnamed label
		{names, 3, "3"}, // past the names
		{nil, 7, "7"},   // channel has no names
		{names, 4294967295, "4294967295"},
	}
	for _, tt := range tests {
		if got := labelName(tt.names, tt.label); got != tt.want {
			t.Errorf("labelName(%v, %d) = %q, want %q",
				tt.names, tt.label, got, tt.want)
		}
	}
}

func TestJoinChannels(t *testing.T) {
	tests := []struct {
		name string
		set  *api.EventChannelSet
		want string
	}{
		{"nil", nil, ""},
		{"empty", &api.EventChannelSet{}, ""},
		{"one", &api.EventChannelSet{ChannelIds: []string{"raw-0"}}, "raw-0"},
		{"several", &api.EventChannelSet{
			ChannelIds: []string{"raw-0", "raw-3", "raw-8"}},
			"raw-0;raw-3;raw-8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := joinChannels(tt.set); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEventRows(t *testing.T) {
	info := &api.EventChannelInfo{
		Id: "events", LabelNames: []string{"u0", "u1"},
	}

	t.Run("all columns", func(t *testing.T) {
		b := &api.EventBatch{
			ChannelId:   "events",
			TimesUs:     []int64{-1500, 2000000},
			DurationsUs: []int64{10, 0},
			Labels:      []uint32{1, 5},
			Values:      []float32{0.1, -2},
			Text:        []string{"a, \"b\"", ""},
			Channels: []*api.EventChannelSet{
				{ChannelIds: []string{"raw-0", "raw-1"}},
				{},
			},
		}
		want := [][]string{
			{"events", "-1500", "10", "u1", "0.1", "a, \"b\"",
				"raw-0;raw-1"},
			{"events", "2000000", "0", "5", "-2", "", ""},
		}
		if got := eventRows(info, b); !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("times only", func(t *testing.T) {
		b := &api.EventBatch{ChannelId: "events", TimesUs: []int64{5}}
		want := [][]string{{"events", "5", "", "", "", "", ""}}
		if got := eventRows(info, b); !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("no info shows label numbers", func(t *testing.T) {
		b := &api.EventBatch{
			ChannelId: "x", TimesUs: []int64{5}, Labels: []uint32{1},
		}
		want := [][]string{{"x", "5", "", "1", "", "", ""}}
		if got := eventRows(nil, b); !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("empty", func(t *testing.T) {
		if got := eventRows(info, &api.EventBatch{}); len(got) != 0 {
			t.Errorf("got %q, want no rows", got)
		}
	})
}

func TestEventsHeader(t *testing.T) {
	want := []string{"channel_id", "time_us", "duration_us", "label",
		"value", "text", "channels"}
	if got := eventsHeader(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestWaveforms(t *testing.T) {
	infos := map[string]*api.EventChannelInfo{
		"a": {Id: "a", WaveformPoints: 3},
		"b": {Id: "b", WaveformPoints: 2},
		"c": {Id: "c"},
	}
	if got := maxWaveformPoints(infos); got != 3 {
		t.Errorf("maxWaveformPoints = %d, want 3", got)
	}
	if got := maxWaveformPoints(nil); got != 0 {
		t.Errorf("maxWaveformPoints(nil) = %d, want 0", got)
	}

	wantHeader := []string{"channel_id", "time_us", "s0", "s1", "s2"}
	if got := waveformsHeader(3); !reflect.DeepEqual(got, wantHeader) {
		t.Errorf("header = %v, want %v", got, wantHeader)
	}
	if got := waveformsHeader(0); len(got) != 2 {
		t.Errorf("header(0) = %v, want 2 columns", got)
	}

	t.Run("rows", func(t *testing.T) {
		b := &api.EventBatch{
			ChannelId: "a",
			TimesUs:   []int64{10, 20},
			Waveforms: []float32{1, 2, 3, 4, 5.5, -6},
		}
		want := [][]string{
			{"a", "10", "1", "2", "3"},
			{"a", "20", "4", "5.5", "-6"},
		}
		if got := waveformRows(b, 3); !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("narrower channel is padded", func(t *testing.T) {
		b := &api.EventBatch{
			ChannelId: "b",
			TimesUs:   []int64{10},
			Waveforms: []float32{1, 2},
		}
		want := [][]string{{"b", "10", "1", "2", ""}}
		if got := waveformRows(b, 3); !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("no waveforms", func(t *testing.T) {
		b := &api.EventBatch{ChannelId: "a", TimesUs: []int64{10}}
		if got := waveformRows(b, 3); got != nil {
			t.Errorf("got %q, want nil", got)
		}
	})
}
