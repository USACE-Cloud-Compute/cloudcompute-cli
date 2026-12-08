package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/invopop/jsonschema"
	"github.com/spf13/cobra"
	"github.com/usace-cloud-compute/cloudcompute"
	. "github.com/usace-cloud-compute/cloudcompute"
	"github.com/usace-cloud-compute/cloudcompute-cli/internal/utils"
)

const (
	DOCKER_PROVIDER          = "docker"
	AWSBATCH_PROVIDER        = "awsbatch"
	K8S_PROVIDER             = "k8s"
	K8SARGO_PROVIDER         = "k8sargo"
	SECRET_MANAGER_IN_MEMORY = "in-memory"
	SECRET_MANAGER_ENV       = "env"
)

// global flags
var (
	computeFile        string
	envFile            string
	jobStore           string
	eventPostProcessor string
	//pluginManifest string //used for register as an alternative to reading manifests from the DAG in the compute file
)

var version string
var commit string
var date string

// commands
var (
	runCmd = &cobra.Command{
		Use:   "run",
		Short: "Run the compute job",
		RunE: func(cmd *cobra.Command, args []string) error {
			compute, err := initCompute()
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error running compute:", err)
				return err
			}

			if jobStore != "" {
				jobStoreWriter, err := utils.NewCsvJobStore(jobStore)
				if err != nil {
					fmt.Fprintln(os.Stderr, "Error creating Job Store file:", err)
					return err
				}
				compute.jobStore = jobStoreWriter
			}

			if eventPostProcessor != "" {
				jsEpp, err := utils.NewJavascriptPostProcessor(eventPostProcessor)
				if err != nil {
					fmt.Fprintln(os.Stderr, "Error loading the event post processor:", err)
					return err
				}
				compute.eventPostProcessor = jsEpp
			}

			if compute.providerType == DOCKER_PROVIDER {
				compute.Register()
			}

			compute.Run()

			if compute.providerType == DOCKER_PROVIDER {
				return compute.WaitForJobs()
			}
			return nil
		},
	}

	registerCmd = &cobra.Command{
		Use:   "register [plugin manifest file]",
		Short: "Register plugins with a compute provider.",
		Long:  "By default, all plugins referenced in the compute file DAG will be registered.  Optionally the command can include a file path to a plugin manifest. If this option is provided, then the register function will only register the given plugin manifest.",
		Args:  cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {

			compute, err := initCompute()
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error running compute:", err)
				return err
			}

			//if there is an argument, it is a pluginManifestFile path
			if len(args) > 0 {
				log.Printf("Registering a single plugin manifest: %s", args[0])
				compute.RegisterManifest(args[0])
				return nil
			} else {
				compute.Register()
				return nil
			}
		},
	}

	exportSchemaCmd = &cobra.Command{
		Use:   "schema [schema-name]",
		Short: "Export a json schema for a compute manifest or plugin manifest.",
		Long:  "Exports a json schema.  Takes either 'compute' or 'plugin' as arguments and exports the respective JSON schema.",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			schemaGen := args[0]
			switch schemaGen {
			case "plugin":
				plugin := cloudcompute.Plugin{}
				schema := jsonschema.Reflect(&plugin)
				json, err := json.MarshalIndent(schema, "", "  ")
				if err != nil {
					return fmt.Errorf("error exporting compute schema: %s", err)
				}
				fmt.Println(string(json))
			case "compute":
				computeManifest := cloudcompute.ComputeManifest{}
				schema := jsonschema.Reflect(&computeManifest)
				json, err := json.MarshalIndent(schema, "", "  ")
				if err != nil {
					return fmt.Errorf("error exporting compute schema: %s", err)
				}
				fmt.Println(string(json))
			default:
				//try and read a compute manifest file
				manifest, err := utils.ReadJson[ComputeManifest](schemaGen)
				if err != nil {
					return fmt.Errorf("error reading manifest %s: %s", schemaGen, err)
				}
				reflector := jsonschema.Reflector{}
				val := deriveSchemaFromValue(&manifest, &reflector)
				json, err := json.MarshalIndent(val, "", "  ")
				if err != nil {
					return fmt.Errorf("error exporting compute schema: %s", err)
				}
				fmt.Println(string(json))

			}
			return nil
		},
	}

	terminateCmd = &cobra.Command{
		Use:   "terminate [level] [id] [message]",
		Short: "Terminate job(s) on a compute provider",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			compute, err := initCompute()
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error running compute:", err)
				return err
			}
			level, id, message := args[0], args[1], args[2]
			compute.Terminate(level, id, message)
			return nil
		},
	}

	logCmd = &cobra.Command{
		Use:   "log [jobID]",
		Short: "Get job logs from a compute provider",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			compute, err := initCompute()
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error getting log:", err)
				return err
			}

			jobID := args[0]
			var token *string = aws.String("")
			for {
				logs, err := compute.GetLog(jobID, token)
				if err != nil {
					fmt.Fprintln(os.Stderr, "Error getting log:", err)
					return err
				}
				if logs.Token == nil || *token == *logs.Token {
					break
				}
				token = logs.Token
				for _, logrow := range logs.Logs {
					fmt.Println(logrow)
				}
			}
			return nil
		},
	}

	statusCmd = &cobra.Command{
		Use:   "status [level] [val]",
		Short: "status summaries",
		RunE: func(cmd *cobra.Command, args []string) error {
			compute, err := initCompute()
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error getting status value(s):", err)
				return err
			}
			level := args[0]
			levelId := args[1]
			compute.provider.Status(compute.computeQueue, JobsSummaryQuery{
				QueryLevel: level,
				QueryValue: JobNameParts{
					Compute: levelId,
				},
				JobSummaryFunction: func(summaries []JobSummary) {
					for _, summary := range summaries {
						startedAt := toTime(summary.StartedAt)
						stoppedAt := toTime(summary.StoppedAt)
						var statusDetail string = "NA"
						if summary.StatusDetail != nil {
							statusDetail = *summary.StatusDetail
						}

						fmt.Printf("\"%s\",\"%s\",\"%s\",\"%s\",\"%s\"\n", summary.JobId, startedAt, stoppedAt, summary.Status, statusDetail)
					}
				},
			})
			return nil
		},
	}

	versionCmd = &cobra.Command{
		Use:   "version",
		Short: "prints the cli version number",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Printf("CLI Version: %s\n", version)
			fmt.Printf("Build: %s\n", commit)
			fmt.Printf("Date: %s\n", date)
			return nil
		},
	}

	rootCmd = &cobra.Command{
		Use:   "cccli",
		Short: "CloudCompute CLI to run, register, terminate, and fetch logs for cloud compute.",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if envFile != "" {
				return setEnv(envFile)
			}
			return nil
		},
	}
)

func toTime(providerTime *int64) string {
	if providerTime == nil {
		return "NA"
	}
	t := time.UnixMilli(*providerTime)
	return t.String()
}

func initializeCommands() {
	//root
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.PersistentFlags().StringVarP(&computeFile, "computeFile", "c", "", "Path to compute file")
	rootCmd.PersistentFlags().StringVarP(&envFile, "envFile", "e", "", "Path to env file")
	//rootCmd.MarkPersistentFlagRequired("computeFile")

	//run
	runCmd.Flags().StringVarP(&jobStore, "jobStore", "j", "", "Optional local csv file for writing the list of jobs submitted to the compute provider")
	runCmd.Flags().StringVarP(&eventPostProcessor, "eventPostProcessor", "p", "", "Optional path to a javascript event post processor for modifying event data (compute manifest, etc) after it is generated by the event generator")

	//register
	//registerCmd.Flags().StringVarP(&pluginManifest, "pluginManifest", "p", "", "Path to plugin manifest file (for registration only)")
}

func main() {
	a := os.Args
	fmt.Println(a)
	initializeCommands()
	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(registerCmd)
	rootCmd.AddCommand(terminateCmd)
	rootCmd.AddCommand(logCmd)
	rootCmd.AddCommand(exportSchemaCmd)
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(versionCmd)

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "unable to run cli:", err)
		os.Exit(1)
	}
}

func initCompute() (*CmdCompute, error) {
	if computeFile == "" {
		//return nil, fmt.Errorf("compute file not provided")
		log.Println("compute file not provided.  Using default compute.json")
		computeFile = "compute.json"
	}

	computefiledir := path.Dir(computeFile)
	err := os.Chdir(computefiledir)
	if err != nil {
		return nil, fmt.Errorf("failed to set working directory to %s: %s", computefiledir, err)
	}
	computeConfig, err := utils.ReadJson[CmdComputeConfig](computeFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Unable to read the compute file:")
		return nil, err
	}

	providerQueue, ok := computeConfig.Provider["queue"].(string)
	if !ok {
		return nil, fmt.Errorf("no queue was specified for the compute provider")
	}
	providerType, ok := computeConfig.Provider["type"]
	if !ok {
		log.Fatalln("No compute provider defined in the compute.json file.")
	}

	var computeProvider ComputeProvider
	switch providerType {
	case DOCKER_PROVIDER:
		log.Println("Using the docker compute provider")
		computeProvider, err = dockerCompute(computeConfig)
	case AWSBATCH_PROVIDER:
		log.Println("Using the AWS Batch compute provider")
		computeProvider, err = awsCompute(computeConfig)
	// case K8S_PROVIDER:
	// 	log.Println("Using the K8S compute provider")
	// 	computeProvider, err = k8sCompute(computeConfig)
	case K8SARGO_PROVIDER:
		log.Println("Using the K8S Argo compute provider")
		computeProvider, err = k8sArgoCompute(computeConfig)
	default:
		log.Fatalf("Invalid compute provider: %s\n", providerType)
	}
	if err != nil {
		return nil, err
	}

	return &CmdCompute{
		provider:       computeProvider,
		computeConfig:  computeConfig,
		computeFileDir: computefiledir,
		computeQueue:   providerQueue,
		providerType:   providerType.(string),
	}, nil
}

func setEnv(envfile string) error {
	vars, err := readLines(envfile)
	if err != nil {
		return err
	}
	for _, v := range vars {
		vals := strings.SplitN(v, "=", 2)
		if len(vals) != 2 {
			return fmt.Errorf("invalid environment variable: %s", v)
		}
		if err := os.Setenv(vals[0], vals[1]); err != nil {
			log.Printf("Unable to set environment variable %s", v)
			return err
		}
	}
	return nil
}

func readLines(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		log.Println(err)
		return nil, err
	}
	defer file.Close()

	var lines []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

/*
example code for defining custom help output
// Override the HelpFunc to exclude [flags] when there are no flags
    exampleSubCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
        if cmd.HasAvailableFlags() {
            cmd.PrintDefaultHelp()
        } else {
            fmt.Fprintf(cmd.OutOrStderr(), "%s\n\n", cmd.Short)
            fmt.Fprintf(cmd.OutOrStderr(), "Usage:\n  %s\n\n", cmd.UseLine())
            if len(cmd.Long) > 0 {
                fmt.Fprintf(cmd.OutOrStderr(), "%s\n\n", cmd.Long)
            }
        }
    })
*/
