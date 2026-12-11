package timeseries

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/config"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/store"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/net/context"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

var eventsCmd = &cobra.Command{
	Use: "events <package-id> [<start_us>] [<end_us>] [<target>] " +
		"[--channel <id> ...] [--waveforms]",
	Short: "Writes a CSV file with the events of a timeseries package.",
	Long: `This function writes the events (for example spikes and
annotations) of a timeseries package to a CSV file. It only works for
packages that have a timeseries-zarr viewer asset. Use
'pennsieve timeseries channels <package-id> --events' to list the event
channels.

The CSV file has one row per event, with the columns channel_id, time_us,
duration_us, label, value, text and channels. Columns that an event
channel does not have are left empty. The label is the label name when
the channel has one, and the label number otherwise. The channels column
holds the ids of the continuous channels the event applies to, joined
with ';'.

The optional start_us and end_us are absolute times in whole
microseconds. Leave one out, or use '-', to leave that side open. By
default the events of every event channel are written. Use [--channel]
one or more times to pick channels.

If no target is specified, the file name is made from the package id.
With [--waveforms] the waveform of every event is also written, to a
second file named after the target with '_waveforms' added. It has the
columns channel_id, time_us, and s0, s1, and so on for each waveform
point.

A read that takes longer than the timeout (default 10m) is cancelled. Use
the [--timeout] flag to change it.
`,
	Args: cobra.RangeArgs(1, 4),
	Run: func(cmd *cobra.Command, args []string) {

		packageId := args[0]

		channels, err := cmd.Flags().GetStringArray("channel")
		if err != nil {
			log.Printf("Error: Cannot get flag \"channel\": %s", err)
			return
		}
		waveforms, err := cmd.Flags().GetBool("waveforms")
		if err != nil {
			log.Printf("Error: Cannot get flag \"waveforms\": %s", err)
			return
		}
		timeout, err := cmd.Flags().GetDuration("timeout")
		if err != nil {
			log.Printf("Error: Cannot get flag \"timeout\": %s", err)
			return
		}

		var startArg, endArg string
		if len(args) > 1 {
			startArg = args[1]
		}
		if len(args) > 2 {
			endArg = args[2]
		}
		startUs, err := parseBound("start_us", startArg)
		if err != nil {
			fmt.Println("\nError:", err)
			return
		}
		endUs, err := parseBound("end_us", endArg)
		if err != nil {
			fmt.Println("\nError:", err)
			return
		}

		target := eventsFileName(packageId, startArg, endArg)
		if len(args) > 3 {
			target = args[3]
		}

		db, _ := config.InitializeDB()
		userSettingsStore := store.NewUserSettingsStore(db)
		s, _ := userSettingsStore.Get()
		if len(s.UseDatasetId) == 0 {
			fmt.Println("\nError: No dataset specified; use " +
				"'pennsieve dataset use <node-id>' to set active dataset.")
			return
		}

		port := viper.GetString("agent.port")
		conn, err := grpc.NewClient(":"+port, []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		}...)
		if err != nil {
			log.Error("Error connecting to GRPC Server: ", err)
			return
		}

		client := api.NewAgentClient(conn)

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		stream, err := client.GetTimeseriesEvents(ctx,
			&api.GetTimeseriesEventsRequest{
				DatasetId:        s.UseDatasetId,
				PackageId:        packageId,
				ChannelIds:       channels,
				StartUs:          startUs,
				EndUs:            endUs,
				IncludeWaveforms: waveforms,
			})
		if err != nil {
			log.Error("Error getting timeseries events: ", err)
			return
		}

		file, err := os.Create(target)
		if err != nil {
			log.Error("Cannot create file: ", err)
			return
		}
		defer file.Close()

		writer := csv.NewWriter(file)
		defer writer.Flush()
		writer.Write(eventsHeader())

		// The waveform file is only created when a batch has waveforms.
		var wfFile *os.File
		var wfWriter *csv.Writer
		defer func() {
			if wfWriter != nil {
				wfWriter.Flush()
				wfFile.Close()
			}
		}()

		infos := map[string]*api.EventChannelInfo{}
		for {
			resp, err := stream.Recv()

			// Server closes connection when done streaming.
			if err == io.EOF {
				stream.CloseSend()
				break
			}
			if err != nil {
				log.Error("Error receiving timeseries events: ", err)
				return
			}

			switch m := resp.MessageData.(type) {
			case *api.GetTimeseriesEventsResponse_Channel:
				infos[m.Channel.GetId()] = m.Channel
			case *api.GetTimeseriesEventsResponse_Events:
				b := m.Events
				for _, row := range eventRows(infos[b.GetChannelId()], b) {
					writer.Write(row)
				}
				if !waveforms || len(b.GetWaveforms()) == 0 {
					continue
				}
				if wfWriter == nil {
					wfTarget := waveformsFileName(target)
					f, err := os.Create(wfTarget)
					if err != nil {
						log.Error("Cannot create file: ", err)
						return
					}
					wfFile = f
					wfWriter = csv.NewWriter(wfFile)
					wfWriter.Write(waveformsHeader(maxWaveformPoints(infos)))
				}
				for _, row := range waveformRows(b, maxWaveformPoints(infos)) {
					wfWriter.Write(row)
				}
			case *api.GetTimeseriesEventsResponse_Error:
				log.Error(m.Error.GetInfo())
			}
		}
	},
}

func init() {
	eventsCmd.Flags().StringArray("channel", nil,
		"Event channel id to read (repeat for more; default is all)")
	eventsCmd.Flags().Bool("waveforms", false,
		"Also write the waveforms to <target>_waveforms.csv")
	eventsCmd.Flags().Duration("timeout", 10*time.Minute,
		"Cancel the read after this long")
}

// parseBound reads an optional absolute time in microseconds. An empty
// string or "-" leaves the bound open, which is a nil result.
func parseBound(name, s string) (*int64, error) {
	if s == "" || s == "-" {
		return nil, nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s %q is not a whole number of "+
			"microseconds", name, s)
	}
	return &v, nil
}

// eventsFileName names the CSV after the last 8 characters of the
// package id, and adds the window when one is given.
func eventsFileName(packageId, start, end string) string {
	short := packageId
	if len(short) > 8 {
		short = short[len(short)-8:]
	}
	name := short + "_events"
	if start != "" || end != "" {
		name += "_" + orDash(start) + "_" + orDash(end)
	}
	return name + ".csv"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// waveformsFileName adds "_waveforms" before the .csv of the target.
func waveformsFileName(target string) string {
	return strings.TrimSuffix(target, ".csv") + "_waveforms.csv"
}

func eventsHeader() []string {
	return []string{"channel_id", "time_us", "duration_us", "label",
		"value", "text", "channels"}
}

// labelName returns the name of a label, or its number when the channel
// has no name for it.
func labelName(names []string, label uint32) string {
	if int64(label) < int64(len(names)) && names[label] != "" {
		return names[label]
	}
	return strconv.FormatUint(uint64(label), 10)
}

// joinChannels joins the continuous channel ids of an event with ';'.
func joinChannels(set *api.EventChannelSet) string {
	return strings.Join(set.GetChannelIds(), ";")
}

// eventRows builds one row per event in the batch. info may be nil when
// the batch arrives without its channel info, and then labels are shown
// as numbers. Columns the batch lacks are empty.
func eventRows(info *api.EventChannelInfo, b *api.EventBatch) [][]string {
	rows := make([][]string, len(b.GetTimesUs()))
	for i, t := range b.GetTimesUs() {
		row := make([]string, 7)
		row[0] = b.GetChannelId()
		row[1] = strconv.FormatInt(t, 10)
		if i < len(b.GetDurationsUs()) {
			row[2] = strconv.FormatInt(b.GetDurationsUs()[i], 10)
		}
		if i < len(b.GetLabels()) {
			row[3] = labelName(info.GetLabelNames(), b.GetLabels()[i])
		}
		if i < len(b.GetValues()) {
			row[4] = strconv.FormatFloat(float64(b.GetValues()[i]),
				'f', -1, 32)
		}
		if i < len(b.GetText()) {
			row[5] = b.GetText()[i]
		}
		if i < len(b.GetChannels()) {
			row[6] = joinChannels(b.GetChannels()[i])
		}
		rows[i] = row
	}
	return rows
}

// maxWaveformPoints is the widest waveform of the channels seen so far.
func maxWaveformPoints(infos map[string]*api.EventChannelInfo) int {
	n := 0
	for _, info := range infos {
		if p := int(info.GetWaveformPoints()); p > n {
			n = p
		}
	}
	return n
}

// waveformsHeader is channel_id, time_us, then s0 to s<points-1>.
func waveformsHeader(points int) []string {
	header := []string{"channel_id", "time_us"}
	for i := 0; i < points; i++ {
		header = append(header, "s"+strconv.Itoa(i))
	}
	return header
}

// waveformRows builds one row per event: the channel id, the time, and
// the waveform points. The waveforms are row-major with the same number
// of points for every event of the batch. A row with fewer points than
// width is padded with empty fields, so all rows line up with the header.
func waveformRows(b *api.EventBatch, width int) [][]string {
	n := len(b.GetTimesUs())
	if n == 0 || len(b.GetWaveforms()) == 0 {
		return nil
	}
	points := len(b.GetWaveforms()) / n
	rows := make([][]string, n)
	for i := range rows {
		row := []string{b.GetChannelId(),
			strconv.FormatInt(b.GetTimesUs()[i], 10)}
		for _, v := range b.GetWaveforms()[i*points : (i+1)*points] {
			row = append(row, strconv.FormatFloat(float64(v), 'f', -1, 32))
		}
		for len(row) < 2+width {
			row = append(row, "")
		}
		rows[i] = row
	}
	return rows
}
