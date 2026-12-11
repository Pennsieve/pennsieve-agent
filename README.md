![Release](https://github.com/Pennsieve/pennsieve-agent/actions/workflows/go.yml/badge.svg?branch=main)
![Version](https://img.shields.io/github/v/release/Pennsieve/pennsieve-agent?include_prereleases)

# pennsieve-agent
The Pennsieve Agent is an installable application that runs on the user's local 
machine. It manages interactions with the Pennsieve client and is a dependency
for the Python client and Command Line Interface.

By installing the Pennsieve Agent, users automatically install the Command Line
Interface (CLI). The Python client needs to be installed separately.


## Features

1. Command Line Interface (leveraging Cobra and Viper)
2. Local SQLite database for userInfo storage and session caching
3. Integration with the Pennsieve-Go Library
4. gRPC server for handling large tasks such as uploading data


## Installing the Pennsieve Agent

### Using the Installers (recommended)

Download the latest installer for your operating system: https://github.com/Pennsieve/pennsieve-agent/releases

- Windows and MacOS release come with graphical wizard installers (.msi and .pkg )

- For *nix environments use `dpkg -i  pennsieve-VERSION_amd64.deb` to install

### From Source

1. Clone the Pennsieve Agent repository
2. Install Golang on the machine
3. Run `go build` or `go install` in the pennsieve-agent folder
4. Symlink "pennsieve" to the output (the linux executable is called 'pennsieve-agent' instead of 'pennsieve')


## Releasing a new version

1. Merge updates into the main branch
2. Create an annotated tag in main of the form `vMAJOR.MINOR.PATCH` (note the leading `v`):

    e.g ```git tag -a v2.1.0 -m "v2.1.0"```

    Given a version number MAJOR.MINOR.PATCH, increment the:

    - MAJOR version when you make incompatible API changes,
    - MINOR version when you add functionality in a backwards compatible manner, and
    - PATCH version when you make backwards compatible bug fixes.

    The `v` prefix is required:
    - Go's [semantic import versioning](https://go.dev/ref/mod#major-version-suffixes) only resolves `v`-prefixed tags. For v2+ the module path is `github.com/pennsieve/pennsieve-agent/v2`; tags without the `v` won't resolve through `go get`.
    - When making a major-version bump (e.g. v2 → v3), update the `/vN` suffix in `go.mod`, every Go import, and `option go_package` in `api/v1/agent.proto` before tagging. Re-run `make compile` to regenerate the Go protobuf bindings.

3. Push the tag to GitHub

    eg. ```git push origin v2.1.0```

This triggers GitHub Actions to publish a release with the same name and build installers for Mac (arm64 + x86_64), Windows, Linux (.deb), and a Docker image.

> Note: Debian's package version field must start with a digit, so `fpm` strips the leading `v` when building the `.deb`. The Linux asset is therefore named `pennsieve_MAJOR.MINOR.PATCH_amd64.deb` (no `v`, underscores per Debian convention) while Mac/Windows assets keep the `v` prefix and use hyphens. The publish workflow handles this asymmetry.


## Building the GRPC Protobuf 
The gRPC server is defined in the ```api/v1/agent.proto``` file. Use the following command to generate the go structs, GRPC client and server interfaces: 

```shell
make compile
```

for Python, use:
```shell
make compile-python
```

### Requires installation of the following:
**protoc**, **protoc-gen-go**, **protoc-gen-go-grpc**

MacOS with [Homebrew](https://brew.sh/)
```
brew install protobuf
brew install protoc-gen-go
brew install protoc-gen-go-grpc
```

## Pennsieve Configuration File
The CLI depends on a configuration file in the ~/.pennsieve folder. You can initialize this file 
with the ```pennsieve-agent config wizard``` command. 

If you are using a profile for a non-standard environment, you can manually add the following key/values to the configuration file:

```shell
api_host = XXXX (eg. https://api.pennsieve.net)
upload_bucket = XXXXX (eg. pennsieve-dev-uploads-v2-use1)
api2_host = XXXX (optional; eg. https://api2.pennsieve.net)
```

The v2 API follows `api_host`: `https://api.<domain>` uses `https://api2.<domain>` (so a profile with
`api_host = https://api.pennsieve.ai` reaches `https://api2.pennsieve.ai`). Set `api2_host` only when it
lives somewhere else.

## Configuration with Environment variables
You can set agent configuration parameters by updating the configuration file or by setting the following Environment Variables:

- PENNSIEVE_AGENT_PORT
- PENNSIEVE_AGENT_UPLOAD_WORKERS
- PENNSIEVE_AGENT_CHUNK_SIZE

You can use environment variables to set your profile using the following variables

- PENNSIEVE_API_KEY
- PENNSIEVE_API_SECRET
- PENNSIEVE_UPLOAD_BUCKET (optional)
- PENNSIEVE_API_HOST (optional)
- PENNSIEVE_API2_HOST (optional; defaults to api2.<domain of PENNSIEVE_API_HOST>)

If you set the PENNSIEVE_API_KEY, the agent will not use the configuration file and use the profile specified in the environment variables. Note that upload bucket and api_host are optional and default to the production version of the platform.

### Specifying Agent Parameters
The Pennsieve Agent is configured with a set of default parameters. You can update these parameters by specifying these in the configuration file. Specifically, you can update:

```shell
[agent]
upload_chunck_size:     The size of each chunk that is uploaded to the platform as part of a multipart upload process
port                    The port on which the agent is available
upload_workers          The number of files that are uploaded simultaneously.
```

### Using workflows

 * Install [nextflow](https://www.nextflow.io/)
   * This will require JDK 8 - 20 to work
   * Add nextflow to your path so it is globally accessible
   * Confirm installation with `nextflow -version`
 * Make your workflow file. See [Demo Workflow](https://github.com/Pennsieve/nextflow_example) example
 * Create file manifest
 * Run manifest upload with workflow flag
   * `pennsieve upload manifest [MANIFEST_ID] --workflow path/to/your/workflow/bids_validator.nf`

### Connecting an AWS account (as a compute resource)

AWS accounts are connected, updated and disconnected in the Pennsieve app, under **Your compute resources**:

 * **Connect AWS account** opens your AWS console on Pennsieve's CloudFormation template; you create the stack there, signed in to the account you're connecting. The template creates the role only in that account. The same dialog offers an **AWS CloudShell** command, if you prefer a terminal that's already signed in. No AWS keys leave your AWS account.
 * **Upgrade** (an account connected before the template) or **Update** (an older template) on an account moves it to a new role from the latest template; the app then links to the old role or stack to delete.
 * **Disconnect** on the account's page removes it.

The agent's `pennsieve account register`, `update-role` and `deregister` are retired: they print where to do this in the app and exit with an error. Older agents wrote `~/.pennsieve/TRUST_POLICY_*.json` and `PERMISSION_POLICY_*.json`; they're no longer used and can be deleted.

## Timeseries

The agent serves timeseries packages to the Python client and to the
`pennsieve timeseries` commands over its gRPC API.

### Where the data comes from

The agent looks up the package's viewer assets and remembers the answer
for a while: until shortly before the asset's signature expires (about
55 minutes), or for 5 minutes when the asset is unsigned or there is none.
If one is a ready `timeseries-zarr` asset, the agent reads the channels,
samples and events straight from that bundle. If the package gets a
new asset, the cached data of the old one is dropped. A package with no
such asset is served from the timeseries API, as before. The reply to
`GetTimeseriesChannels` has a `source` field that says which one was
used: `timeseries-zarr` or `timeseries`.

A package that has just gained a `timeseries-zarr` asset can keep
reporting `source = timeseries` until the remembered answer runs out.
Set `refresh` on `GetTimeseriesChannels` or
`GetTimeseriesRangeForChannels` (`-r` on `pennsieve timeseries channels`)
to check again right away.

Once the agent has chosen the bundle, a failure is reported as an error.
It does not fall back to the timeseries API. The bundle is cached under
`~/.pennsieve/timeseries-zarr`. `pennsieve timeseries reset` clears the
cache of a package, or of every package.

### Channels and samples

Every channel has a `kind` (`continuous` or `event`) and a `rate_hz`, the
exact sampling rate. The float32 `rate` is still there for older clients.
Event channels are only listed when `include_events` is set.

`GetTimeseriesRangeForChannels` takes the window as `start_us` and
`end_us`, in whole microseconds. They win over the float `start_time` and
`end_time` when set. With `relative_time` they count from the start of the
earliest channel asked for.

The `start` and `end` of each data message are the absolute times, in
microseconds, of the first and the last sample in `data`. A channel with
gaps in its recording sends each run of samples as its own sequence of
messages and sends nothing for a gap. NaN samples inside a run stay in
`data`.

### Events

Event channels hold things like spikes and annotations. Read them with
`GetTimeseriesEvents`. The agent sends one `EventChannelInfo` per channel,
then batches of events with their times, and the durations, labels,
values, text, channel sets and waveforms that the channel has. Waveforms
are only sent when `include_waveforms` is set. Packages without a
`timeseries-zarr` asset have no events, and the call fails.

### Command line

```shell
# List the channels. --events adds the event channels.
pennsieve timeseries channels <package-id> [--events]

# Write one channel to a CSV file.
pennsieve timeseries get <package-id> <channel-id> <start_us> <end_us>

# Write the events to a CSV file, and the waveforms to a second one.
pennsieve timeseries events <package-id> [start_us] [end_us] [--waveforms]
```

Use `-r` with `get` to give the window in seconds from the start of the
channel. Both `get` and `events` stop after 10 minutes, or after the time
you give with `--timeout`.

## Logging
We are using the [logrus](https://github.com/sirupsen/logrus) library for logging.

## Testing
We are using the [testify](https://github.com/stretchr/testify) package for unit testing Golang code. 

The goal is to keep testing simple and effective. There is no need to make testing itself complex. 


## Database Migrations
The Pennsieve-Agent leverages golang-migrate for the local sqlite3 database migrations.

To create a new migration file, use the following command in the terminal
```shell
migrate create -ext sql -dir db/migrations -seq create_or_import_tables
```
