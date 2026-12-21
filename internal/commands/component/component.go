// Package component holds the `component` command group: install, list and
// uninstall intermediate components (projects between the platform and a leaf
// app, e.g. dantofa/auth) from their component.yaml bundles.
package component

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/dantofa/platform/internal/clients/kube"
	localclient "github.com/dantofa/platform/internal/clients/local"
	"github.com/dantofa/platform/internal/clients/registry"
	componentcore "github.com/dantofa/platform/internal/core/component"
	fluxcore "github.com/dantofa/platform/internal/core/flux"
	localcore "github.com/dantofa/platform/internal/core/local"
	"github.com/dantofa/platform/internal/render"
)

// packagesDirEnv is where `--all` looks for bundles: the devbox profile.
const packagesDirEnv = "DEVBOX_PACKAGES_DIR"

// tokenEnv is the registry token's fallback, so CI need not put it on a command
// line.
const tokenEnv = "DCTL_REGISTRY_TOKEN"

// creds are the registry credential flags shared by install and publish.
type creds struct{ username, token string }

func (c *creds) flags(cmd *cobra.Command, use string) {
	cmd.Flags().StringVar(&c.token, "token", "", "Registry token "+use+" (default $"+tokenEnv+"); "+
		"without one, the Docker keychain (~/.docker/config.json) or an anonymous pull.")
	cmd.Flags().StringVar(&c.username, "username", "", "Username paired with --token (ghcr.io ignores it).")
}

func (c *creds) resolve() componentcore.Credentials {
	token := c.token
	if token == "" {
		token = os.Getenv(tokenEnv)
	}
	return componentcore.Credentials{Username: c.username, Password: token}
}

// target is how a command reaches the cluster: a local kind cluster by name
// (--cluster), else a kubeconfig. The registry flags only matter on kind, where
// install publishes to the cluster's registry.
type target struct {
	kubeconfig, cluster, registryName string
	registryPort                      int
}

// connect returns a client for the target cluster.
func (t *target) connect(ctx context.Context) (*kube.Client, error) {
	if t.cluster == "" {
		return kube.NewFromPath(t.kubeconfig)
	}
	kc, err := localcore.GetKubeconfig(ctx, localclient.NewKindClient(), t.cluster)
	if err != nil {
		return nil, err
	}
	return kube.NewFromKubeconfig([]byte(kc))
}

// publisher publishes to the local registry; install uses it only when the
// cluster's type is local.
func (t *target) publisher() componentcore.Publisher {
	return localcore.ComponentPublisher{
		Client: localclient.NewKindClient(), RegistryName: t.registryName, RegistryPort: t.registryPort,
	}
}

// NewCmd builds the `component` resource group.
func NewCmd() *cobra.Command {
	t := &target{}
	cmd := &cobra.Command{
		Use:   "component",
		Short: "Install intermediate components (e.g. dantofa/auth) from their bundles.",
		Long: "A component is a project between the platform and a leaf app that ships a " +
			"component.yaml next to its flux/ tree (in a devbox profile, $" + packagesDirEnv +
			"/<name>/). Installing one delivers its source -- an OCI push to the kind " +
			"registry on a local cluster, a GitRepository pinned to its commit on DOKS -- " +
			"and applies its reconcile roots, after checking the cluster has the platform " +
			"version, layers and components it requires.",
		SilenceUsage: true,
	}
	f := cmd.PersistentFlags()
	f.StringVar(&t.kubeconfig, "kubeconfig", "", "Kubeconfig path (defaults to $KUBECONFIG / ~/.kube/config).")
	f.StringVar(&t.cluster, "cluster", "", "Local (kind) cluster to target by name, instead of --kubeconfig.")
	f.StringVar(&t.registryName, "registry-name", localcore.DefaultRegistryName, "Local only: the in-cluster OCI registry name.")
	f.IntVar(&t.registryPort, "registry-port", localcore.DefaultRegistryPort, "Local only: the registry's host port.")
	cmd.AddCommand(newInstallCmd(t), newListCmd(t), newUninstallCmd(t), newPublishCmd())
	return cmd
}

func newInstallCmd(t *target) *cobra.Command {
	var (
		all        bool
		from, sets []string
		unsets     []string
		wait       bool
		dryRun     bool
		timeout    time.Duration
		cred       creds
	)
	cmd := &cobra.Command{
		Use:   "install [dir | oci://repository@sha256:...]",
		Short: "Install or update a component from its bundle directory or registry artifact. Idempotent.",
		Long: "Install the component whose component.yaml is in dir, or with --all every " +
			"bundle in $" + packagesDirEnv + " plus each --from dir, in dependency order.\n\n" +
			"An oci:// reference installs a component published by the platform's " +
			"publish-component workflow straight from its registry, reading component.yaml " +
			"from the artifact: no bundle needed, on any cluster type. A :tag is resolved and " +
			"pinned to its digest. On DOKS, a bundle whose manifest sets spec.source.oci also " +
			"installs that registry artifact (its revision's tag) rather than cloning git. " +
			"Registry artifacts are pinned by digest and their cosign signature is verified " +
			"by Flux.\n\n" +
			"A setting takes its value from --set name=value, else its env variable, else " +
			"the value already installed -- so a re-install without them keeps it. --unset " +
			"name clears one.\n\n" +
			"--dry-run validates the bundles and prints the install order without " +
			"contacting the cluster.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			switch {
			case all && len(args) > 0:
				return render.Fail(errors.New("give a bundle directory or --all, not both"))
			case !all && len(args) == 0:
				return render.Fail(errors.New("give a bundle directory, or --all to install every bundle found"))
			case !all && len(from) > 0:
				return render.Fail(errors.New("--from adds bundles to --all"))
			}
			set, err := fluxcore.ParseVarAssignments(sets)
			if err != nil {
				return render.Fail(err)
			}
			opts := componentcore.InstallOptions{
				Set: set, Unset: unsets, Env: os.Getenv, Wait: wait, Timeout: timeout,
				Registry: registry.Client{}, Creds: cred.resolve(),
			}
			var bundles []componentcore.Bundle
			switch {
			case all:
				bundles, err = componentcore.Discover(os.Getenv(packagesDirEnv), from)
			case componentcore.IsRemote(args[0]):
				var b componentcore.Bundle
				b, err = componentcore.LoadRemote(ctx, opts.Registry, args[0], opts.Creds)
				bundles = []componentcore.Bundle{b}
			default:
				var b componentcore.Bundle
				b, err = componentcore.LoadBundle(args[0])
				bundles = []componentcore.Bundle{b}
			}
			if err != nil {
				return render.Fail(err)
			}
			if dryRun {
				plan, err := componentcore.DryRun(bundles)
				if err != nil {
					return render.Fail(err)
				}
				return render.JSON(plan)
			}
			if all && len(bundles) == 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: no component bundles found (in $%s or --from)\n", packagesDirEnv)
				return render.JSON([]componentcore.InstallResult{})
			}
			kc, err := t.connect(ctx)
			if err != nil {
				return render.Fail(err)
			}
			if !all {
				res, err := componentcore.Install(ctx, kc, t.publisher(), bundles[0], opts)
				if err != nil {
					return render.Fail(err)
				}
				return render.JSON(res)
			}
			results, err := componentcore.InstallAll(ctx, kc, t.publisher(), bundles, opts)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(results)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&all, "all", false, "Install every bundle in $"+packagesDirEnv+" (and --from), in dependency order.")
	f.StringArrayVar(&from, "from", nil, "With --all: another bundle directory to include (repeatable; replaces a profile bundle of the same name).")
	f.StringArrayVar(&sets, "set", nil, "Setting value name=value (repeatable).")
	f.StringArrayVar(&unsets, "unset", nil, "Clear an installed setting (repeatable).")
	f.BoolVar(&wait, "wait", false, "Block until every root is Ready, up to --timeout per component.")
	f.DurationVar(&timeout, "timeout", 30*time.Minute, "How long --wait waits for each component.")
	f.BoolVar(&dryRun, "dry-run", false, "Validate the bundles and print the install order; touch no cluster.")
	cred.flags(cmd, "for a private registry artifact, also minted as the source's pull secret")
	return cmd
}

func newPublishCmd() *cobra.Command {
	var (
		opts componentcore.PublishOptions
		cred creds
	)
	cmd := &cobra.Command{
		Use:   "publish <dir>",
		Short: "Publish a component bundle to its registry repository, tagged with its revision.",
		Long: "Push the bundle in dir -- its flux/ tree plus component.yaml, stamped with the " +
			"repository, source and revision it is published as -- as a Flux artifact tagged " +
			"with the revision (a full commit SHA), and print its digest. The platform's " +
			"publish-component workflow runs this and then signs the digest with cosign; " +
			"`component install` only accepts registry artifacts signed that way.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Creds = cred.resolve()
			res, err := componentcore.Publish(cmd.Context(), registry.Client{}, args[0], opts)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(res)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Repository, "repository", "", "Registry repository, e.g. ghcr.io/dantofa/auth (default: the manifest's spec.source.oci).")
	f.StringVar(&opts.Revision, "revision", "", "Commit SHA to publish as, also the tag (default: the manifest's spec.source.revision).")
	f.StringVar(&opts.SourceURL, "source-url", "", "Repository URL to record (default: the manifest's spec.source.url).")
	cred.flags(cmd, "to push with")
	return cmd
}

func newListCmd(t *target) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List installed components, their revision, roots and readiness.",
		Long: "List the components installed on the cluster, read from the labels on their " +
			"roots. A component whose bundle in $" + packagesDirEnv + " is at another revision " +
			"is flagged outdated.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			bundles, err := componentcore.Discover(os.Getenv(packagesDirEnv), nil)
			if err != nil {
				// A broken bundle must not hide what is installed.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: not comparing with local bundles: %v\n", err)
				bundles = nil
			}
			kc, err := t.connect(ctx)
			if err != nil {
				return render.Fail(err)
			}
			installed, err := componentcore.List(ctx, kc, bundles)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(installed)
		},
	}
}

func newUninstallCmd(t *target) *cobra.Command {
	var opts componentcore.UninstallOptions
	cmd := &cobra.Command{
		Use:   "uninstall <name>",
		Short: "Delete (--yes) or suspend (--suspend) an installed component.",
		Long: "Uninstall a component. Its roots prune, so deleting them deletes everything " +
			"they applied -- a component's database included -- which is why --yes is " +
			"required; --suspend stops reconciling instead and keeps everything. Refused " +
			"while another installed component requires it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kc, err := t.connect(cmd.Context())
			if err != nil {
				return render.Fail(err)
			}
			res, err := componentcore.Uninstall(cmd.Context(), kc, args[0], opts)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(res)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&opts.Yes, "yes", false, "Delete the roots and the source, and so everything they applied.")
	f.BoolVar(&opts.Suspend, "suspend", false, "Suspend the roots instead, keeping everything in place.")
	return cmd
}
