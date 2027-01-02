// Package local holds the `local` command group: kind development clusters
// wired to an internal OCI registry, over the local clients.
package local

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/dantofa/platform"
	cfclient "github.com/dantofa/platform/internal/clients/cloudflare"
	"github.com/dantofa/platform/internal/clients/kube"
	localclient "github.com/dantofa/platform/internal/clients/local"
	fluxcore "github.com/dantofa/platform/internal/core/flux"
	localcore "github.com/dantofa/platform/internal/core/local"
	teardowncore "github.com/dantofa/platform/internal/core/teardown"
	"github.com/dantofa/platform/internal/render"
	"github.com/dantofa/platform/internal/version"
)

// Teardown drain bounds (see the DOKS delete command): wait for the tunnel
// controller to remove the Cloudflare records after the Ingresses are deleted.
const (
	teardownTimeout  = 3 * time.Minute
	teardownInterval = 5 * time.Second
)

func newCFClient(token string) (teardowncore.CloudflareAPI, error) {
	return cfclient.New(token)
}

// NewCmd builds the `local` resource group. The Nix package bundles the
// runtime CLIs (kind/flux/docker) on PATH, so the group is always present; a
// missing tool surfaces a clear "not installed" error from the command.
func NewCmd() *cobra.Command {
	local := &cobra.Command{
		Use:          "local",
		Short:        "Manage local (kind) development clusters.",
		SilenceUsage: true,
	}
	local.AddCommand(newLocalClusterCmd())
	return local
}

func nameArg(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return localcore.DefaultClusterName
}

func newLocalClusterCmd() *cobra.Command {
	cluster := &cobra.Command{
		Use:          "cluster",
		Short:        "Manage local (kind) development clusters.",
		SilenceUsage: true,
	}
	cluster.AddCommand(
		newLocalListCmd(),
		newLocalCreateCmd(),
		newLocalBootstrapCmd(),
		newLocalPushCmd(),
		newLocalDeleteCmd(),
		newLocalConnectCmd(),
	)
	return cluster
}

// backupNamespace is where the local backup stack (SeaweedFS + Velero) runs. It
// matches the namespace the flux/local manifests target and the reused
// flux/cluster/velero stack declares.
const backupNamespace = "velero"

// dbBackupNamespace holds the database-backup contract (db-backup-credential +
// db-backup-target). On DOKS dctl writes that pair itself; on kind the values are
// static and come from flux/local, so the namespace is ensured here for the same
// reason the velero one is -- the flux/cluster/cloudnative-pg stack stays its
// sole declaring owner.
const dbBackupNamespace = "cnpg-system"

func newLocalBootstrapCmd() *cobra.Command {
	var (
		fluxVersion, registryName, artifactName, tag, platformPath string
		sourceName, baseDomain                                     string
		bwToken, bwProjectID, bwOrgID                              string
		metricsRemote                                              bool
		grafanaCloud                                               bool
		env                                                        string
		scanConcurrency                                            int
	)
	cmd := &cobra.Command{
		Use:   "bootstrap [name]",
		Short: "Publish the local GitOps tree, install Flux, and wire it up.",
		Long: "Self-contained bring-up: publish the working-tree flux/ to the " +
			"in-cluster registry, install Flux, and apply two OCI reconcile roots: " +
			"`local-requirements` (./flux/local, the in-cluster SeaweedFS backup " +
			"target) and `cluster` (./flux/cluster, the shared Velero + Kyverno " +
			"stacks), the latter ordered after the former. Run once after `create` " +
			"(no separate `push` needed first); use `push` afterwards to publish " +
			"edits.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := nameArg(args)
			// Checked before anything touches the cluster.
			if _, err := localcore.ScanValues(scanConcurrency); err != nil {
				return render.Fail(err)
			}
			kindClient := localclient.NewKindClient()

			kubeconfig, err := localcore.GetKubeconfig(ctx, kindClient, name)
			if err != nil {
				return render.Fail(err)
			}
			kc, err := kube.NewFromKubeconfig([]byte(kubeconfig))
			if err != nil {
				return render.Fail(err)
			}

			// Publish the platform's flux/ tree first, so the OCIRepository the
			// bootstrap registers can pull it immediately (no separate `push`).
			// By default that is the tree embedded in this binary (its own rev),
			// so it works from any directory; --platform-path overrides it with
			// a checkout (e.g. uncommitted edits).
			pushed, err := pushPlatform(ctx, kindClient, kc, platformPath, artifactName, tag,
				localcore.DefaultRegistryPort)
			if err != nil {
				return render.Fail(err)
			}

			// Create the velero namespace imperatively before Flux reconciles, so
			// no local Flux stack has to declare it (the reused flux/cluster/velero
			// stack stays its sole owner) and the local backup manifests can be
			// applied into it. Mirrors the DOKS CLI's EnsureNamespace.
			if err := kc.EnsureNamespace(ctx, backupNamespace); err != nil {
				return render.Fail(err)
			}
			if err := kc.EnsureNamespace(ctx, dbBackupNamespace); err != nil {
				return render.Fail(err)
			}
			if err := localcore.ProvisionScanValues(ctx, kc, scanConcurrency); err != nil {
				return render.Fail(err)
			}

			// Plant the ESO secret-zero (Bitwarden token); project/org scope the
			// ClusterSecretStore via cluster-vars below. All default from the bws
			// env the CI already injects.
			if bwToken == "" {
				bwToken = os.Getenv("BWS_ACCESS_TOKEN")
			}
			if bwProjectID == "" {
				bwProjectID = os.Getenv("BWS_PROJECT_ID")
			}
			if bwOrgID == "" {
				bwOrgID = os.Getenv("BWS_ORGANIZATION_ID")
			}
			if err := fluxcore.ValidateBitwardenConfig(bwToken, bwProjectID, bwOrgID); err != nil {
				return render.Fail(err)
			}
			if err := fluxcore.ProvisionESOAccessToken(ctx, kc, bwToken); err != nil {
				return render.Fail(err)
			}

			url, err := localcore.InClusterArtifactURL(ctx, kindClient, registryName, artifactName)
			if err != nil {
				return render.Fail(err)
			}
			// Local always pulls OCI. flux/local is local-only so it hardcodes its
			// source; only the shared flux/cluster root propagates the source into
			// its portable stacks. cluster waits on local-requirements so the
			// backup target exists before Velero substitutes it.
			roots := []fluxcore.ReconcileRoot{
				{Name: fluxcore.LocalRequirementsRootName, Path: fluxcore.DefaultLocalSourcePath},
				{
					Name:       fluxcore.ClusterRootName,
					Path:       fluxcore.DefaultSourcePath,
					DependsOn:  []string{fluxcore.LocalRequirementsRootName},
					Substitute: true,
				},
				// Local CA layer: a cert-manager-minted self-signed root plus the
				// local-ca ClusterIssuer the ingress cert is issued from. Waits on
				// cert-manager-config, which ships the `selfsigned` ClusterIssuer that
				// mints the root (and the Certificate CRD itself). Substitutes
				// ${base_domain}: the root is name-constrained to it, so trusting it
				// in a browser cannot vouch for any other site.
				{
					Name:       fluxcore.LocalCARootName,
					Path:       fluxcore.DefaultLocalCAPath,
					DependsOn:  []string{fluxcore.CertManagerConfigName},
					Substitute: true,
				},
				// Ingress layer: local Traefik on a NodePort Service that kind
				// publishes to the host's real :80/:443 (no Cloudflare/tunnel, so no
				// bws token — hence no eso-config dependency). Serves the same
				// vanilla Ingresses as DOKS via the default IngressClass. Waits on
				// local-ca: its default-cert Certificate names that ClusterIssuer, and
				// cert-manager fails the CertificateRequest IssuerNotFound if the
				// issuer is not there when the Certificate is applied.
				{
					Name:       fluxcore.IngressRootName,
					Path:       fluxcore.DefaultLocalIngressPath,
					DependsOn:  []string{fluxcore.LocalCARootName},
					Substitute: true,
				},
				// Echo test backend, deployed on kind by default. After the ingress
				// layer so its default IngressClass exists and echo.${base_domain}
				// is routable.
				{
					Name:       fluxcore.EchoRootName,
					Path:       fluxcore.DefaultEchoPath,
					DependsOn:  []string{fluxcore.IngressRootName},
					Substitute: true,
				},
			}
			// Opt-in remote metrics destination: a secondary in-cluster Prometheus
			// receiver + a second Alloy remote_write destination (a GC/remote
			// stand-in for measuring active series + DPM locally).
			if metricsRemote {
				roots = append(roots, fluxcore.MetricsRemoteReconcileRoot())
			}
			// Opt-in Grafana Cloud metrics destination (the real remote; needs the
			// GRAFANA_CLOUD_ACCESS_* bws secrets). Independent of --metrics-remote.
			if grafanaCloud {
				roots = append(roots, fluxcore.GrafanaCloudReconcileRoot())
			}
			dnsZone, err := fluxcore.DNSZone(baseDomain)
			if err != nil {
				return render.Fail(err)
			}
			vars := map[string]string{
				fluxcore.VarBaseDomain:         baseDomain,
				fluxcore.VarClusterName:        name,
				fluxcore.VarBitwardenOrgID:     bwOrgID,
				fluxcore.VarBitwardenProjectID: bwProjectID,
				fluxcore.VarDNSZone:            dnsZone,
				fluxcore.VarStorageClass:       fluxcore.StorageClassLocal,
				fluxcore.VarEnv:                env,
				fluxcore.VarPlatformVersion:    version.Version,
				fluxcore.VarClusterType:        fluxcore.ClusterTypeLocal,
			}
			// kind has no cloud cost, so the cost dashboard's price constants are all
			// zero — the ${...} keys still exist so substitution stays valid and the
			// cost panels simply read 0.
			maps.Copy(vars, fluxcore.CostVars(0, 0, 0, 0))
			res, err := fluxcore.Bootstrap(ctx, kc, kc, fluxVersion,
				fluxcore.SourceSpec{
					Type: fluxcore.SourceOCI, Name: sourceName, URL: url, Revision: tag, Insecure: true,
				}, vars, roots)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(map[string]any{
				"cluster":        name,
				"artifact":       pushed.Artifact,
				"flux_source":    res.Source,
				"oci_url":        res.URL,
				"revision":       res.Revision,
				"kustomizations": res.Kustomizations,
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&fluxVersion, "flux-version", fluxcore.DefaultFluxVersion, "Flux distribution version (exact or semver range) for the FluxInstance; must be one the pinned Flux Operator ships.")
	f.StringVar(&registryName, "registry-name", localcore.DefaultRegistryName, "In-cluster OCI registry name the OCIRepository pulls from.")
	f.StringVar(&artifactName, "artifact-name", localcore.DefaultArtifactName, "OCI artifact name (matches `push`).")
	f.StringVar(&platformPath, "platform-path", "",
		"Publish this platform checkout instead of the flux/ tree embedded in dctl.")
	f.StringVarP(&tag, "tag", "t", localcore.DefaultArtifactTag, "OCI tag to track.")
	f.StringVar(&sourceName, "source-name", fluxcore.DefaultSourceName, "Name of the Flux OCIRepository the roots pull from.")
	f.StringVar(&baseDomain, "base-domain", "", "Cluster ingress FQDN (${base_domain} in cluster-vars). Required; for local, a wildcard-DNS value like 127.0.0.1.nip.io resolves to localhost.")
	f.BoolVar(&metricsRemote, "metrics-remote", false,
		"Deploy a secondary in-cluster Prometheus receiver and forward metrics to it (a remote/Grafana-Cloud stand-in for measuring active series + DPM).")
	f.BoolVar(&grafanaCloud, "grafana-cloud", false,
		"Forward a curated metrics subset to Grafana Cloud (needs the GRAFANA_CLOUD_ACCESS_{URL,USER,TOKEN} bws secrets). The real remote; not for preview.")
	f.StringVar(&env, "env", "local",
		"Deployment environment label (${env}) applied to metrics sent to a shared remote stack, alongside the cluster name.")
	f.IntVar(&scanConcurrency, "scan-concurrency", localcore.DefaultScanConcurrency,
		"Most trivy-operator scan jobs run at once. Kept low on kind: each job is disk-heavy, and the disk is shared with etcd.")
	_ = cmd.MarkFlagRequired("base-domain")
	f.StringVar(&bwToken, "bitwarden-token", "", "Bitwarden machine-account token for the ESO secret-zero (default $BWS_ACCESS_TOKEN).")
	f.StringVar(&bwProjectID, "bitwarden-project-id", "", "Bitwarden project ID for the ClusterSecretStore (default $BWS_PROJECT_ID).")
	f.StringVar(&bwOrgID, "bitwarden-org-id", "", "Bitwarden organization ID for the ClusterSecretStore (default $BWS_ORGANIZATION_ID).")
	return cmd
}

func newLocalListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List local clusters.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clusters, err := localcore.ListClusters(cmd.Context(), localclient.NewKindClient())
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(clusters)
		},
	}
}

func newLocalCreateCmd() *cobra.Command {
	var (
		registryName, kubeconfig string
		registryPort             int
		controlPlanes, workers   int
		verbose                  bool
	)
	cmd := &cobra.Command{
		Use:   "create [name]",
		Short: "Create a kind cluster wired to an internal OCI registry.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kubePath, err := localcore.ResolveKubeconfigPath(kubeconfig, os.Getenv("KUBECONFIG"))
			if err != nil {
				return render.Fail(err)
			}
			client := localclient.NewKindClient(localclient.WithProgress(verbose))
			result, err := localcore.CreateCluster(cmd.Context(), client,
				nameArg(args), registryName, registryPort, controlPlanes, workers, kubePath)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(result)
		},
	}
	f := cmd.Flags()
	f.StringVar(&registryName, "registry-name", localcore.DefaultRegistryName,
		"Name of the internal OCI registry container.")
	f.IntVar(&registryPort, "registry-port", localcore.DefaultRegistryPort,
		"Host port the registry is pushable on.")
	f.IntVar(&controlPlanes, "control-planes", localcore.DefaultControlPlaneNodes,
		"Number of control-plane nodes (>1 for an HA control plane).")
	f.IntVar(&workers, "workers", localcore.DefaultWorkerNodes,
		"Number of worker nodes (0 for a single-node control-plane).")
	f.BoolVar(&verbose, "verbose", false,
		"Stream kind's provisioning progress to stderr as it runs.")
	f.StringVar(&kubeconfig, "kubeconfig", "", kubeconfigFlagHelp("Where to write the cluster's kubeconfig"))
	return cmd
}

// kubeconfigFlagHelp describes a local --kubeconfig flag's default resolution
// (localcore.ResolveKubeconfigPath). ~/.kube/config is never the default.
func kubeconfigFlagHelp(what string) string {
	return what + " (default $KUBECONFIG, else " + localcore.DefaultKubeconfigPath +
		"; a multi-entry $KUBECONFIG is rejected)."
}

// pushPlatform publishes the platform artifact: the checkout at platformPath when
// given, else the flux/ tree embedded in this binary. rec (nil: none) is the
// target cluster's reconciler.
func pushPlatform(ctx context.Context, client *localclient.KindClient, rec localcore.SourceReconciler, platformPath, name, tag string, registryPort int) (localcore.PushResult, error) {
	if platformPath != "" {
		return localcore.PushArtifact(ctx, client, rec, name, tag, platformPath, registryPort, localcore.Provenance{})
	}
	return localcore.PushPlatformArtifact(ctx, client, rec, platform.Flux, version.Version, name, tag, registryPort)
}

func newLocalPushCmd() *cobra.Command {
	var (
		path, name, tag, cluster, registryName string
		sourceURL, revision                    string
		registryPort                           int
	)
	cmd := &cobra.Command{
		Use:   "push",
		Short: "Publish the project as an OCI artifact and register its Flux source.",
		Long: "Publish a directory as an OCI artifact to the local registry. For a " +
			"downstream artifact (any --name other than the platform's `platform`), also " +
			"create or update the matching OCIRepository on the cluster, pointed at the " +
			"in-cluster registry, so no registry URL needs deriving. The source is " +
			"skipped, with a note on stderr and a source_skipped reason in the result, when " +
			"--cluster does not exist (the artifact is still published).\n\n" +
			"The artifact is stamped with the current directory's git remote and commit. " +
			"--source-url and --revision override them (e.g. to publish a component bundle " +
			"under its own provenance); with both given, git is not needed at all.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			client := localclient.NewKindClient()

			// Resolve the target cluster first: the push's reconcile and the
			// source registration both go to it, through its own kubeconfig --
			// never the ambient context, which may name an unrelated cluster.
			// A nil reconciler (no such cluster) skips the reconcile.
			var rec localcore.SourceReconciler
			var kc *kube.Client
			kubeconfig, err := localcore.GetKubeconfig(ctx, client, cluster)
			var notFound *localcore.LocalClusterNotFoundError
			switch {
			case errors.As(err, &notFound):
			case err != nil:
				return render.Fail(err)
			default:
				kc, err = kube.NewFromKubeconfig([]byte(kubeconfig))
				if err != nil {
					return render.Fail(err)
				}
				rec = kc
			}

			var result localcore.PushResult
			if name == localcore.DefaultArtifactName && (sourceURL != "" || revision != "") {
				return render.Fail(errors.New("--source-url/--revision do not apply to the platform artifact, " +
					"which is stamped with the platform's own source and version"))
			}
			if path == "" && name == localcore.DefaultArtifactName {
				// The platform artifact: the embedded tree, not the cwd's flux/.
				result, err = pushPlatform(ctx, client, rec, "", name, tag, registryPort)
			} else {
				if path == "" {
					path = localcore.DefaultArtifactPath
				}
				result, err = localcore.PushArtifact(ctx, client, rec, name, tag, path, registryPort,
					localcore.Provenance{Source: sourceURL, Revision: revision})
			}
			if err != nil {
				return render.Fail(err)
			}

			if rec == nil {
				// Published only. Say so: a typo'd --cluster must not look like a
				// push that registered a source.
				result.SourceSkipped = localcore.SkipNoCluster(cluster)
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"note: %s; artifact published, no OCIRepository registered\n", result.SourceSkipped)
				return render.JSON(result)
			}
			result.OCIRepository, result.SourceSkipped, err = localcore.RegisterSource(ctx, client,
				kc, registryName, name, tag)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(result)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&path, "path", "p", "",
		"Directory to package as the OCI artifact (default: the embedded platform tree for --name platform, else .).")
	f.StringVar(&name, "name", localcore.DefaultArtifactName, "OCI repository name (also the OCIRepository's name).")
	f.StringVarP(&tag, "tag", "t", localcore.DefaultArtifactTag, "OCI tag.")
	f.StringVar(&cluster, "cluster", localcore.DefaultClusterName, "Local cluster to register the OCIRepository on.")
	f.StringVar(&registryName, "registry-name", localcore.DefaultRegistryName, "In-cluster OCI registry name the OCIRepository pulls from.")
	f.IntVar(&registryPort, "registry-port", localcore.DefaultRegistryPort, "Host port of the local registry.")
	f.StringVar(&sourceURL, "source-url", "", "Source URL to stamp on the artifact (default: the checkout's origin remote).")
	f.StringVar(&revision, "revision", "", "Revision to stamp on the artifact (default: <branch>@sha1:<commit> of the checkout).")
	return cmd
}

func newLocalDeleteCmd() *cobra.Command {
	var (
		force, noTeardown bool
		kubeconfig        string
	)
	cmd := &cobra.Command{
		Use:   "delete [name]",
		Short: "Delete a local cluster. Idempotent: succeeds if already absent.",
		Long: "Delete a local cluster. First deletes its tofu-controller Terraform " +
			"objects and waits for them to go (running destroy where they set " +
			"destroyResourcesOnDeletion), then gracefully tears down its ingress so the " +
			"tunnel controller removes the Cloudflare records (and they are not " +
			"orphaned once the cluster is gone). --no-teardown skips this; --force " +
			"deletes anyway if teardown fails. Then removes the kubeconfig file create " +
			"wrote, but only if it holds nothing except this cluster's credentials.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := nameArg(args)
			kubePath, err := localcore.ResolveKubeconfigPath(kubeconfig, os.Getenv("KUBECONFIG"))
			if err != nil {
				return render.Fail(err)
			}
			out := map[string]any{}
			if !noTeardown {
				res, err := teardownCluster(ctx, name, force)
				if err != nil {
					return err // already rendered
				}
				if res != nil {
					out["teardown"] = res
				}
			}
			res, err := localcore.DeleteCluster(ctx, localclient.NewKindClient(), name, kubePath)
			if err != nil {
				return render.Fail(err)
			}
			if res.Kubeconfig.Skipped == localcore.SkipKubeconfigForeign {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: %s: %s\n", res.Kubeconfig.Path, res.Kubeconfig.Skipped)
			}
			if res.Name != "" {
				out["name"] = res.Name
			}
			out["kubeconfig"] = res.Kubeconfig
			return render.JSON(out)
		},
	}
	f := cmd.Flags()
	f.StringVar(&kubeconfig, "kubeconfig", "", kubeconfigFlagHelp("Kubeconfig file create wrote, removed after the cluster"))
	f.BoolVar(&force, "force", false, "Delete even if graceful ingress teardown fails (may orphan DNS records).")
	f.BoolVar(&noTeardown, "no-teardown", false, "Skip graceful ingress teardown and destroy immediately.")
	return cmd
}

// teardownCluster runs the graceful ingress/DNS drain before a local cluster is
// destroyed, returning its result (nil when there was nothing to tear down or
// it failed under --force). A cluster that no longer exists is a no-op. On
// failure it renders the error and returns it unless force is set (then it
// warns and proceeds).
func teardownCluster(ctx context.Context, name string, force bool) (*teardowncore.Result, error) {
	kubeconfig, err := localcore.GetKubeconfig(ctx, localclient.NewKindClient(), name)
	if err != nil {
		var notFound *localcore.LocalClusterNotFoundError
		if errors.As(err, &notFound) {
			return nil, nil // nothing to tear down
		}
		return nil, teardownFailed(fmt.Errorf("reading kubeconfig for teardown: %w", err), force)
	}
	kc, err := kube.NewFromKubeconfig([]byte(kubeconfig))
	if err != nil {
		return nil, teardownFailed(fmt.Errorf("connecting to cluster for teardown: %w", err), force)
	}
	res, err := teardowncore.Run(ctx, kc, kc, newCFClient, nil, teardownTimeout, teardownInterval)
	if err != nil {
		return nil, teardownFailed(err, force)
	}
	return &res, nil
}

func teardownFailed(err error, force bool) error {
	if force {
		fmt.Fprintln(os.Stderr, "warning: ingress teardown failed, deleting anyway (--force):", err)
		return nil
	}
	render.Error(err)
	return render.ErrHandled
}

func newLocalConnectCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "connect [name]",
		Short: "Write a local cluster's kubeconfig to a file.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := nameArg(args)
			kubeconfig, err := localcore.GetKubeconfig(cmd.Context(), localclient.NewKindClient(), name)
			if err != nil {
				return render.Fail(err)
			}
			if err := render.WriteOwnerOnly(output, kubeconfig); err != nil {
				return render.Fail(err)
			}
			return render.JSON(map[string]string{"name": name, "kubeconfig": output})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", ".kubeconfig", "Where to write the kubeconfig.")
	return cmd
}
