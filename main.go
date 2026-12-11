package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/infinispan/infinispan-operator/controllers/constants"
	"github.com/infinispan/infinispan-operator/launcher/listener"
	"github.com/infinispan/infinispan-operator/launcher/operator"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	// +kubebuilder:scaffold:imports
)

func main() {
	if len(os.Args) < 2 {
		exit()
	}

	zapOpts := zap.Options{
		Encoder:         getLogEncoder(),
		StacktraceLevel: zapcore.PanicLevel,
	}

	// Set level only if the env var is set so using --zap-devel as an argument can still overwrite log level
	if constants.OperatorLogLevel != "" {
		zapOpts.Level = getLogLevel()
	}

	// Operator Flags
	operatorFs := flag.NewFlagSet("operator", flag.ExitOnError)
	metricsAddr := operatorFs.String("metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	probeAddr := operatorFs.String("health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	enableLeaderElection := operatorFs.Bool("leader-elect", false, "Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
	zapOpts.BindFlags(operatorFs)

	// Listener Flags
	listenerFs := flag.NewFlagSet("listener", flag.ExitOnError)
	listenerFs.String("kubeconfig", "", "Paths to a kubeconfig. Only required if out-of-cluster.")
	listenerNs := listenerFs.String("namespace", "", "The namespace of the Infinispan cluster.")
	listenerCluster := listenerFs.String("cluster", "", "The name of the Infinispan cluster.")
	zapOpts.BindFlags(listenerFs)

	switch os.Args[1] {
	case "operator":
		parse(operatorFs, os.Args[2:])
		operator.New(operator.Parameters{
			MetricsBindAddress:     *metricsAddr,
			HealthProbeBindAddress: *probeAddr,
			LeaderElection:         *enableLeaderElection,
			ZapOptions:             &zapOpts,
		})
	case "listener":
		parse(listenerFs, os.Args[2:])
		if *listenerNs == "" {
			listenerFs.Usage()
			os.Exit(1)
		}
		listener.New(context.Background(), listener.Parameters{
			Namespace:  *listenerNs,
			Cluster:    *listenerCluster,
			ZapOptions: &zapOpts,
		})
	default:
		exit()
	}
}

func exit() {
	fmt.Println("expected 'operator' or 'listener' subcommands")
	os.Exit(1)
}

func parse(flags *flag.FlagSet, args []string) {
	if err := flags.Parse(args); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func getLogLevel() zapcore.Level {
	level, err := zapcore.ParseLevel(constants.OperatorLogLevel)
	if err != nil {
		// Default to Info so the Operator doesn't crash
		return zapcore.InfoLevel
	}
	return level
}

func getLogEncoder() zapcore.Encoder {
	encoderConfig := uberzap.NewProductionEncoderConfig()
	encoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder

	if strings.ToLower(constants.OperatorLogFormat) == "json" {
		return zapcore.NewJSONEncoder(encoderConfig)
	}

	// Default to Console. Wrap it to drop redundant controller-runtime context fields and truncate the
	// reconcileID, keeping development logs readable. JSON output above keeps the full field set.
	encoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder
	return &consoleFieldTrimmer{Encoder: zapcore.NewConsoleEncoder(encoderConfig)}
}

// consoleReconcileIDLen is the number of leading characters of the reconcileID retained in console output.
// The full UUID is kept in JSON output.
const consoleReconcileIDLen = 8

// consoleFieldTrimmer wraps a zapcore.Encoder to make console (development) logs easier to read. It drops
// low-value context fields that controller-runtime injects on every line and truncates the reconcileID:
//
//   - controllerGroup / controllerKind (and the webhook equivalents) are dropped
//   - the reconcile-target reference (keyed by its Kind, e.g. "Infinispan": {name, namespace}) is dropped,
//     as it duplicates the flat namespace/name fields
//   - reconcileID is truncated to its first segment
//
// It is applied ONLY to the console encoder; JSON output (production) keeps the full field set so that log
// aggregators can still filter/group on every field.
//
// WithValues fields are written into the encoder via the ObjectEncoder Add* methods when a derived logger is
// constructed (not via EncodeEntry), so the trimming is done there. kindKey records the controllerKind /
// webhookKind value as it passes through, so the matching Kind-keyed reference field can be dropped; it is
// carried across Clone because controller-runtime derives a new logger (and clones the encoder) per
// WithValues call.
type consoleFieldTrimmer struct {
	zapcore.Encoder
	kindKey string
}

func (e *consoleFieldTrimmer) Clone() zapcore.Encoder {
	return &consoleFieldTrimmer{Encoder: e.Encoder.Clone(), kindKey: e.kindKey}
}

func (e *consoleFieldTrimmer) AddString(key, value string) {
	switch key {
	case "controllerGroup", "webhookGroup":
		return
	case "controllerKind", "webhookKind":
		e.kindKey = value // remember the Kind so its duplicate reference field can be dropped
		return
	case "reconcileID":
		value = truncateReconcileID(value)
	}
	if e.dropsKindRef(key) {
		return
	}
	e.Encoder.AddString(key, value)
}

func (e *consoleFieldTrimmer) AddReflected(key string, value interface{}) error {
	if e.dropsKindRef(key) {
		return nil
	}
	if key == "reconcileID" {
		e.Encoder.AddString(key, truncateReconcileID(stringify(value)))
		return nil
	}
	return e.Encoder.AddReflected(key, value)
}

func (e *consoleFieldTrimmer) dropsKindRef(key string) bool {
	return e.kindKey != "" && key == e.kindKey
}

func truncateReconcileID(id string) string {
	if len(id) > consoleReconcileIDLen {
		return id[:consoleReconcileIDLen]
	}
	return id
}

// stringify renders a field value as a string, handling fmt.Stringer and named string types such as
// k8s types.UID (which backs reconcileID and is logged as a reflected value).
func stringify(v interface{}) string {
	if s, ok := v.(fmt.Stringer); ok {
		return s.String()
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
		return rv.String()
	}
	return fmt.Sprint(v)
}
