package timeseries

import (
	"fmt"
	"os"

	"github.com/jedib0t/go-pretty/v6/table"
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

const processingNote = `Note: files must be fully processed on Pennsieve before their
channels are available. If this package is still processing or is not a
viewable timeseries dataset, no channels will be returned.`

var ChannelsCmd = &cobra.Command{
	Use:   "channels <package_id>",
	Short: "Prints the channels for a given package",
	Long:  "This method displays a list of the channels for a given package.\n\n" + processingNote,
	Args:  cobra.MinimumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {

		package_id := args[0]

		doRefresh, err := cmd.Flags().GetBool("refresh_cache")
		if err != nil {
			log.Printf("Error: Cannot get flag \"refresh_cache\": %s", err)
			return
		}

		includeEvents, err := cmd.Flags().GetBool("events")
		if err != nil {
			log.Printf("Error: Cannot get flag \"events\": %s", err)
			return
		}

		// Getting the active dataset
		db, _ := config.InitializeDB()
		userSettingsStore := store.NewUserSettingsStore(db)
		s, _ := userSettingsStore.Get()
		if len(s.UseDatasetId) == 0 {
			fmt.Println("\nError: No dataset specified; use 'pennsieve dataset use <node-id>' to set active dataset.")
			return
		}

		// Now open GRPC and request channels from server
		port := viper.GetString("agent.port")
		conn, err := grpc.NewClient(":"+port, grpc.WithTransportCredentials(insecure.NewCredentials()))

		if err != nil {
			log.Println("Error connecting to GRPC Server: ", err)
			return
		}

		client := api.NewAgentClient(conn)

		response, err := client.GetTimeseriesChannels(context.Background(), &api.GetTimeseriesChannelsRequest{
			DatasetId:     s.UseDatasetId,
			PackageId:     package_id,
			Refresh:       doRefresh,
			IncludeEvents: includeEvents,
		})
		if err != nil {
			log.Println("Error retrieving channels: ", err)
			return
		}

		PrettyPrintList(response.Channel, package_id, response.Source)

	},
}

func init() {
	ChannelsCmd.Flags().BoolP("refresh_cache", "r",
		false, "Should refresh cache of channels")
	ChannelsCmd.Flags().Bool("events", false,
		"Also list event channels (timeseries-zarr packages only)")
}

// channelsTitle is the table title. The source is the same for every
// row, so it goes here instead of in a column.
func channelsTitle(pkg, source string) string {
	if source == "" {
		return fmt.Sprintf("Channels - %s", pkg)
	}
	return fmt.Sprintf("Channels - %s (source: %s)", pkg, source)
}

// channelKind returns the kind to show. Agents that predate the kind
// field leave it empty, and every channel they list is continuous.
func channelKind(kind string) string {
	if kind == "" {
		return "continuous"
	}
	return kind
}

func PrettyPrintList(ch []*api.TimeseriesChannel, pkg, source string) {
	t := table.NewWriter()
	t.SetOutputMirror(os.Stdout)
	t.SetTitle(channelsTitle(pkg, source))
	t.AppendHeader(table.Row{"NAME", "KIND", "RATE", "UNIT", "NODE ID",
		"START TIME", "END TIME"})
	for _, d := range ch {
		t.AppendRow([]interface{}{d.Name, channelKind(d.Kind), d.Rate,
			d.Unit, d.Id, d.StartTime, d.EndTime})
	}

	t.Render()
}
