package timeseries

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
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

var getCmd = &cobra.Command{
	Use: "get <package-id> <channel-id> <start-time> <end-time> " +
		"[<target>]",
	Short: "Writes a CSV file from a range of a timeseries package.",
	Long: `This function returns a CSV file with the data for a single
channel of a timeseries package. The CSV file will have two columns, the
first with the timestamps, the second with the values. It will have a
single header row with the scientific units of the columns.

Users can provide an optional target file-name. If no target is
specified, the file name will include the channel name and the time-range
of the request.

By default the start- and end-time are absolute times in whole
microseconds (UTC). By setting the [-r | --relative_time] flag, they are
seconds relative to the start of the channel instead, and can have a
fraction.

A read that takes longer than the timeout (default 10m) is cancelled. Use
the [--timeout] flag to change it.
`,
	Args: cobra.MinimumNArgs(4),
	Run: func(cmd *cobra.Command, args []string) {

		packageId := args[0]
		channelId := args[1]

		doRelativeTime, err := cmd.Flags().GetBool("relative_time")
		if err != nil {
			log.Printf("Error: Cannot get flag \"relative_time\": %s", err)
			return
		}

		timeout, err := cmd.Flags().GetDuration("timeout")
		if err != nil {
			log.Printf("Error: Cannot get flag \"timeout\": %s", err)
			return
		}

		startUs, endUs, err := parseWindow(args[2], args[3], doRelativeTime)
		if err != nil {
			fmt.Println("\nError:", err)
			return
		}

		target := defaultFileName(channelId, args[2], args[3])
		if len(args) > 4 {
			target = args[4]
		}

		db, _ := config.InitializeDB()
		userSettingsStore := store.NewUserSettingsStore(db)
		s, _ := userSettingsStore.Get()
		if len(s.UseDatasetId) == 0 {
			fmt.Println("\nError: No dataset specified; use 'pennsieve dataset use <node-id>' to set active dataset.")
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
		stream, err := client.GetTimeseriesRangeForChannels(ctx,
			&api.GetTimeseriesRangeRequest{
				DatasetId:    s.UseDatasetId,
				PackageId:    packageId,
				ChannelIds:   []string{channelId},
				StartUs:      &startUs,
				EndUs:        &endUs,
				Refresh:      false,
				RelativeTime: doRelativeTime,
			})
		if err != nil {
			log.Error("Error getting timeseries range: ", err)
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

		gotData := false
		firstBlock := uint64(0)
		for {
			req, err := stream.Recv()

			// Server closes connection when done streaming.
			if err == io.EOF {
				stream.CloseSend()
				break
			}
			if err != nil {
				log.Error("Error receiving timeseries range: ", err)
				return
			}

			// Check Message Type
			switch req.Type {
			case api.GetTimeseriesRangeResponse_CHANNEL_INFO:

				log.Info("Got Channel Info")

				ch := req.GetChannel()
				// Check if this message arrives before first block
				if !gotData {
					writer.Write(csvHeader(ch))
				} else {
					log.Error("Received channel-info after blocks, ignoring info.")
				}

			case api.GetTimeseriesRangeResponse_RANGE_DATA:
				d := req.GetData()

				if !gotData {
					firstBlock = d.Start
				}
				gotData = true

				base := d.Start
				if doRelativeTime {
					base = d.Start - firstBlock
				}
				for _, row := range csvRows(base, d.GetRateHz(), d.GetRate(),
					d.GetData()) {
					writer.Write(row)
				}

			case api.GetTimeseriesRangeResponse_ERROR:
				err := req.GetError()
				log.Error(err.GetInfo())
			}
		}
	},
}

func init() {

	getCmd.Flags().BoolP("relative_time", "r",
		false, "Use relative time from start of channel in sec.")
	getCmd.Flags().Duration("timeout", 10*time.Minute,
		"Cancel the read after this long")

}

// defaultFileName names the CSV after the last 8 characters of the
// channel id (or all of it, when it is shorter) and the requested window.
func defaultFileName(channelId, start, end string) string {
	short := channelId
	if len(short) > 8 {
		short = short[len(short)-8:]
	}
	return fmt.Sprintf("%s_%s_%s.csv", short, start, end)
}

// parseWindow turns the start and end arguments into microseconds.
// Absolute times must be whole microseconds. With relative set, they are
// seconds, with an optional fraction, from the start of the channel.
func parseWindow(start, end string, relative bool) (int64, int64, error) {
	parse := func(name, s string) (int64, error) {
		if !relative {
			v, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("%s %q is not a whole number of "+
					"microseconds", name, s)
			}
			return v, nil
		}
		v, err := strconv.ParseFloat(s, 64)
		// The bound keeps the product within int64.
		if err != nil || math.IsNaN(v) || math.Abs(v) > 9e12 {
			return 0, fmt.Errorf("%s %q is not a number of seconds",
				name, s)
		}
		return int64(math.Round(v * 1e6)), nil
	}

	startUs, err := parse("start-time", start)
	if err != nil {
		return 0, 0, err
	}
	endUs, err := parse("end-time", end)
	if err != nil {
		return 0, 0, err
	}
	return startUs, endUs, nil
}

// sampleRate prefers the exact rate_hz. Servers that predate it send 0
// there, and only the float32 rate.
func sampleRate(rateHz float64, rate float32) float64 {
	if rateHz != 0 {
		return rateHz
	}
	return float64(rate)
}

// csvHeader is the first row: the channel name, then the rate and unit.
func csvHeader(ch *api.GetTimeseriesRangeResponse_ChannelInfo) []string {
	return []string{
		ch.GetName(),
		fmt.Sprintf("%sHz - %s",
			strconv.FormatFloat(sampleRate(ch.GetRateHz(), ch.GetRate()),
				'f', -1, 64),
			ch.GetUnit()),
	}
}

// csvRows builds one [timestamp, value] row per sample. start is the time
// of the first sample in microseconds, and the samples are 1e6/rate
// microseconds apart.
func csvRows(start uint64, rateHz float64, rate float32,
	data []float32) [][]string {

	step := 0.0
	if r := sampleRate(rateHz, rate); r > 0 {
		step = 1e6 / r
	}
	rows := make([][]string, len(data))
	for i, value := range data {
		rows[i] = []string{
			strconv.FormatFloat(float64(start)+step*float64(i), 'f', -1, 64),
			strconv.FormatFloat(float64(value), 'f', -1, 64),
		}
	}
	return rows
}
