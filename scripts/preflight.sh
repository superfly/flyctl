#!/bin/bash
set -euo pipefail

ref=
group=
# Legacy support for numeric sharding (deprecated)
total=
index=
out=

while getopts r:g:t:i:o: name
do
    case "$name" in
        r)
	    ref="$OPTARG"
	    ;;
        g)
	    group="$OPTARG"
	    ;;
        t)
	    total="$OPTARG"
	    ;;
        i)
	    index="$OPTARG"
	    ;;
        o)
	    out="$OPTARG"
	    ;;
        ?)
	    printf "Usage: %s: [-r REF] [-g GROUP] [-t TOTAL] [-i INDEX] [-o FILE]\n" $0
            exit 2
	    ;;
    esac
done

shift $(($OPTIND - 1))

test_opts=
if [[ "$ref" != "refs/heads/master" ]]; then
    test_opts=-short
fi

test_log="$(mktemp)"
function finish {
  rm "$test_log"
}
trap finish EXIT

set +e

# Define test groups based on logical groupings
if [[ -n "$group" ]]; then
    test_skip_pattern=
    test_parallel=
    case "$group" in
        apps)
            test_pattern="^TestAppsV2"
            test_skip_pattern="^TestAppsV2Config_ProcessGroups$"
            # Each test owns a random app and workdir. Cap this shard lower
            # because its longest cases exercise multiple Machine lifecycles.
            test_parallel=2
            ;;
        apps-process-groups)
            test_pattern="^TestAppsV2Config_ProcessGroups$"
            ;;
        deploy)
            test_pattern="^Test(FlyDeploy|Deploy)"
            # The isolated deploy behavior tests run in parallel after the
            # serial builder and organization-wide tests finish. Keep the
            # fanout bounded so the test org does not trade time for flakes.
            test_parallel=3
            # Slow deploy tests have independent matrix jobs so they do not
            # consume the shared deploy package timeout.
            test_skip_pattern="^Test(Deploy$|DeployDetach$|DeployNodeApp$|FlyDeployBasicNodeWithWGEnabled$|FlyDeploy_Dockerfile$|FlyDeploy_DeployToken_.*|FlyDeploy_BlueGreen|FlyDeploy_(DeployMachinesCheck|NoServiceDeployMachinesCheck)$)"
            ;;
        deploy-builds)
            test_pattern="^Test(DeployNodeApp|FlyDeploy_Dockerfile)$"
            test_parallel=3
            ;;
        deploy-tokens)
            test_pattern="^TestFlyDeploy_DeployToken_"
            test_parallel=3
            ;;
        deploy-wireguard-mode)
            test_pattern="^TestFlyDeployBasicNodeWithWGEnabled$"
            ;;
        deploy-detach)
            test_pattern="^TestDeployDetach$"
            ;;
        deploy-fixtures)
            test_pattern="^TestDeploy$"
            ;;
        deploy-machine-checks)
            test_pattern="^TestFlyDeploy_(DeployMachinesCheck|NoServiceDeployMachinesCheck)$"
            ;;
        bluegreen)
            test_pattern="^TestFlyDeploy_BlueGreen"
            # These tests use separate apps and no shared builder. Keep the
            # fanout bounded while they exercise live Machine lifecycle paths.
            test_parallel=3
            ;;
        launch)
            test_pattern="^Test(FlyLaunch|Launch)"
            # App-isolated launch tests run after the two serial builder tests.
            # Bound the live Machine and volume fanout within this shard.
            test_parallel=3
            test_skip_pattern="^TestFlyLaunch(WithBuildSecrets|BasicNodeApp)$"
            ;;
        launch-builds)
            test_pattern="^TestFlyLaunch(WithBuildSecrets|BasicNodeApp)$"
            ;;
        scale)
            test_pattern="^TestFlyScale"
            ;;
        volume)
            test_pattern="^TestVolume"
            ;;
        console)
            test_pattern="^TestFlyConsole"
            ;;
        logs)
            test_pattern="^TestFlyLogs"
            ;;
        machine)
            test_pattern="^TestFlyMachine"
            ;;
        postgres)
            test_pattern="^TestPostgres"
            # Flex failover can spend several minutes retrying cluster creation.
            # Run it separately so earlier postgres tests do not exhaust its budget.
            test_skip_pattern="^TestPostgres_FlexFailover$"
            ;;
        postgres-flex-failover)
            test_pattern="^TestPostgres_FlexFailover$"
            ;;
        tokens)
            test_pattern="^TestTokens"
            ;;
        wireguard)
            test_pattern="^TestFlyWireguard"
            ;;
        sprites)
            test_pattern="^TestSprites$"
            ;;
        sprites-2)
            # The same test in an org whose new sprites are Sprites 2. It
            # fails if the org gives it any other kind.
            test_pattern="^TestSprites$"
            export FLY_PREFLIGHT_TEST_SPRITES_2=true
            ;;
        misc)
            test_pattern="^Test(ErrOutput|ImageLabel|NoPublicIP)"
            ;;
        harness)
            # Offline tests of the testlib harness itself against a fake binary.
            test_pattern="^Test(AppCleanup|AppCreate|Collect|MachinePolling|PGCreate|RegionCodesAtOffset)"
            ;;
        *)
            echo "Unknown test group: $group"
            echo "Available groups: apps, apps-process-groups, deploy, deploy-builds, deploy-tokens, deploy-wireguard-mode, deploy-detach, deploy-fixtures, bluegreen, deploy-machine-checks, launch, launch-builds, scale, volume, console, logs, machine, postgres, postgres-flex-failover, tokens, wireguard, sprites, sprites-2, misc, harness"
            exit 1
            ;;
    esac

    # A healthy shard should finish in roughly three minutes including setup.
    # Keep a short ceiling so new serial waits and live-resource hangs fail fast
    # instead of turning one bad preflight into a 15-minute CI tail.
    test_timeout=5m
    if [[ "$group" == "volume" || "$group" == "bluegreen" ]]; then
        # Snapshot polling and the initial deploy can each take 5m on
        # their own. Leave room for setup, assertions and app cleanup.
        test_timeout=10m
    fi
    if [[ "$group" == "postgres" ]]; then
        # A timed-out create and its cleanup can each take 5m. Leave room
        # for a retry plus the 3m reserved for assertions and final cleanup.
        test_timeout=15m
    fi
    if [[ "$group" == "postgres-flex-failover" ]]; then
        # Three create attempts and their cleanup can exceed the default package timeout.
        test_timeout=45m
    fi
    go_test_args=(-tags=integration -v -timeout="$test_timeout")
    if [[ "$group" == "harness" ]]; then
        go_test_args+=(-race)
    fi
    if [[ -n "$test_opts" ]]; then
        go_test_args+=("$test_opts")
    fi
    if [[ -n "$test_skip_pattern" ]]; then
        go_test_args+=(-skip "$test_skip_pattern")
    fi
    if [[ -n "$test_parallel" ]]; then
        go_test_args+=(-parallel "$test_parallel")
    fi
    go_test_args+=(-run "$test_pattern" github.com/superfly/flyctl/test/preflight/...)

    if [[ "$group" != "harness" && -x "${FLY_PREFLIGHT_TEST_BINARY:-}" ]]; then
        binary_args=(-test.v -test.timeout="$test_timeout")
        if [[ -n "$test_opts" ]]; then
            binary_args+=(-test.short)
        fi
        if [[ -n "$test_skip_pattern" ]]; then
            binary_args+=(-test.skip "$test_skip_pattern")
        fi
        if [[ -n "$test_parallel" ]]; then
            binary_args+=(-test.parallel "$test_parallel")
        fi
        binary_args+=(-test.run "$test_pattern")
        "$FLY_PREFLIGHT_TEST_BINARY" "${binary_args[@]}" | tee "$test_log"
    else
        go test "${go_test_args[@]}" | tee "$test_log"
    fi
    test_status=$?
# Legacy numeric sharding using gotesplit (deprecated)
elif [[ -n "$total" && -n "$index" ]]; then
    gotesplit \
        -total "$total" \
        -index "$index" \
        github.com/superfly/flyctl/test/preflight/... \
        -- --tags=integration -v -timeout=15m $test_opts | tee "$test_log"
    test_status=$?
else
    echo "Error: Must specify either -g GROUP or both -t TOTAL and -i INDEX"
    exit 1
fi

set -e

if [[ -n "$out" ]]; then
    awk '/^--- FAIL:/{ printf("%s ", $3) }' "$test_log" >> "$out"
    echo >> "$out"
fi

exit $test_status
