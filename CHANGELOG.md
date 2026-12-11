**Unreleased**
- Serve timeseries channels, samples and events from `timeseries-zarr`
  viewer assets, so packages that only have one can be read. Other
  packages use the timeseries API as before
- New `GetTimeseriesEvents` call and `pennsieve timeseries events`
  command for event channels
- Channels have a `kind` and an exact `rate_hz`, and
  `GetTimeseriesChannels` says its `source`
- `GetTimeseriesRangeForChannels` takes `start_us` and `end_us` in
  microseconds
- `pennsieve timeseries channels` shows the kind and source, and has an
  `--events` flag
- Fix `pennsieve timeseries get` for channel ids shorter than 8
  characters, for reads that take longer than 10 seconds, and for errors
  while streaming

**1.2.9**
- Fix to enable setting a dataset for use when agent is configured with ENV vars
- Checking that agent runs when starting in daemon mode
- Fixing bug in config when creating a profile name with spaces

**1.2.8**
- Fix for Mac installation process after changes to an external dependency

**1.2.5**
- Calculating SHA256 for files during upload
- Bug fix to terminate sync-handlers post uploading files
- Updated mechanisms to handle credentials provided in ENV variables.

**1.2.4**
- Added apihost information to the active user GRPC endpoint response

**1.2.3**
- Updated Agent to better handle configuration file parameters and ENV variables
- Fix 'dataset find' command

**1.2.2**
- Refactored Agent to allow users to start agent without config file using ENV Variables

**1.2.0**
- Improved: Wrapping services in Interfaces and restructuring packages
- Fixed: time-out of AWS session due to race-condition

**1.1.20**
- Added Version method to GRPC server instead of CLI.

**1.1.17**
- Version command in agent
- non-blocking manifest synchronization
- Checking for finalized files for 15min after upload complete
- Parallelized syncing of manifest

**1.1.16**
- Improved checking for existing process for Pennsieve Agent when starting service.
- Improved mechanism for stopping Pennsieve Agent using GRPC command instead of PID.

**1.1.15**
- Adding centralized error handling for GRPC errors
- (fix) Adding preRun action on Dataset List, and Find methods
