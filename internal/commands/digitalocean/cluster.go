package digitalocean

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/spf13/cobra"

	cfclient "github.com/dantofa/platform/internal/clients/cloudflare"
	doclient "github.com/dantofa/platform/internal/clients/digitalocean"
	"github.com/dantofa/platform/internal/clients/kube"
	docore "github.com/dantofa/platform/internal/core/digitalocean"
	"github.com/dantofa/platform/internal/core/edgecert"
	fluxcore "github.com/dantofa/platform/internal/core/flux"
	teardowncore "github.com/dantofa/platform/internal/core/teardown"
	"github.com/dantofa/platform/internal/render"
	platformversion "github.com/dantofa/platform/internal/version"
)

// Teardown drain bounds: how long to wait for the ingress controller to remove
// the Cloudflare records after the Ingresses are deleted, and the poll cadence.
const (
	teardownTimeout  = 3 * time.Minute
	teardownInterval = 5 * time.Second
)

// Edge-certificate issuance is Cloudflare-side and takes minutes; poll gently.
const (
	edgeCertTimeout  = 20 * time.Minute
	edgeCertInterval = 10 * time.Second
	cloudflareEnvVar = "CLOUDFLARE_CERT_TOKEN"
)

// newCFClient adapts the cloudflare client constructor to the teardown factory
// signature (concrete -> interface).
func newCFClient(token string) (teardowncore.CloudflareAPI, error) {
	return cfclient.New(token)
}

func newClusterCmd() *cobra.Command {
	var token string
	cluster := &cobra.Command{
		Use:          "cluster",
		Short:        "Manage DigitalOcean Kubernetes (DOKS) clusters.",
		SilenceUsage: true,
	}
	cluster.PersistentFlags().StringVar(&token, "token", "",
		"DigitalOcean API token (defaults to $DIGITALOCEAN_ACCESS_TOKEN).")

	cluster.AddCommand(
		newClusterListCmd(&token),
		newClusterCreateCmd(&token),
		newClusterUpdateCmd(&token),
		newClusterConnectCmd(&token),
		newClusterDeleteCmd(&token),
		newClusterBootstrapCmd(&token),
		newClusterAuditCmd(&token),
		newEdgeCertCmd(),
	)
	return cluster
}

func newClusterListCmd(token *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all clusters.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			clusters, err := docore.ListClusters(cmd.Context(), client)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(clusters)
		},
	}
}

func newClusterCreateCmd(token *string) *cobra.Command {
	var (
		name, region, version, poolSize string
		poolCount, poolMin, poolMax     int
		ha, wait                        bool
		tags                            []string
		waitTimeout                     float64
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a DOKS cluster.",
		Long: "Create a DOKS cluster. The node pool is always named \"system\" with " +
			"autoscaling enabled, and auto-upgrade and surge-upgrade are always on. " +
			"Only HA, node sizing and tags are configurable.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			pool := docore.BuildNodePool("system", poolSize, poolCount, poolMin, poolMax)
			slug, warning, err := docore.ResolveVersion(cmd.Context(), client, version, platformversion.KubernetesVersion)
			if err != nil {
				return render.Fail(err)
			}
			if warning != "" {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning:", warning)
			}
			spec := docore.BuildCreateSpec(name, region, slug, pool, tags, ha)
			result, err := docore.CreateCluster(cmd.Context(), client, spec)
			if err != nil {
				return render.Fail(err)
			}
			if wait {
				result, err = docore.WaitForRunning(cmd.Context(), client, name,
					time.Duration(waitTimeout*float64(time.Second)), docore.DefaultPollInterval)
				if err != nil {
					return render.Fail(err)
				}
			}
			return render.JSON(result)
		},
	}
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "Cluster name.")
	_ = cmd.MarkFlagRequired("name")
	f.StringVar(&region, "region", "nyc3", "Region slug, e.g. nyc3.")
	f.StringVar(&version, "version", "", `Kubernetes version: a slug, "latest", or e.g. v1.37.0 (newest matching minor). `+
		`Defaults to the minor a local kind cluster runs when this build is stamped with it `+
		`(falling back to DigitalOcean's newest, with a warning, if it lacks that minor), else "latest".`)
	f.StringVar(&poolSize, "node-pool-size", "s-2vcpu-4gb", "Primary node pool droplet size slug.")
	f.IntVar(&poolCount, "node-pool-count", 2, "Initial node count.")
	f.IntVar(&poolMin, "node-pool-min", 2, "Minimum nodes (autoscaling).")
	f.IntVar(&poolMax, "node-pool-max", 10, "Maximum nodes (autoscaling).")
	f.BoolVar(&ha, "ha", false, "Enable HA control plane.")
	f.StringArrayVar(&tags, "tag", nil, "A cluster tag; repeatable.")
	f.BoolVar(&wait, "wait", false, "Wait until the cluster reaches the running state.")
	f.Float64Var(&waitTimeout, "wait-timeout", 900, "Seconds to wait for running (with --wait).")
	return cmd
}

func newClusterUpdateCmd(token *string) *cobra.Command {
	var (
		ha, clearTags bool
		tags          []string
	)
	cmd := &cobra.Command{
		Use:   "update <name>",
		Short: "Update a cluster's mutable fields (HA, tags).",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if clearTags && len(tags) > 0 {
				return fmt.Errorf("--clear-tags and --tag are mutually exclusive")
			}
			// No tag flags = leave tags untouched; --clear-tags = replace with [];
			// --tag = replace with the given tags.
			var tagsPtr *[]string
			switch {
			case clearTags:
				empty := []string{}
				tagsPtr = &empty
			case len(tags) > 0:
				tagsPtr = &tags
			}
			client, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			spec := docore.BuildUpdateSpec(tagsPtr, ha)
			result, err := docore.UpdateCluster(cmd.Context(), client, args[0], spec)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(result)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&ha, "ha", false, "Enable HA control plane.")
	f.StringArrayVar(&tags, "tag", nil, "Replace the cluster tags; repeatable.")
	f.BoolVar(&clearTags, "clear-tags", false, "Remove all tags from the cluster.")
	return cmd
}

func newClusterConnectCmd(token *string) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "connect <name>",
		Short: "Fetch a cluster's kubeconfig and write it to a local file.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			kubeconfig, err := docore.GetKubeconfig(cmd.Context(), client, args[0])
			if err != nil {
				return render.Fail(err)
			}
			if err := render.WriteOwnerOnly(output, kubeconfig); err != nil {
				return render.Fail(err)
			}
			return render.JSON(map[string]string{"name": args[0], "kubeconfig": output})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", ".kubeconfig", "Where to write the kubeconfig.")
	return cmd
}

func newClusterDeleteCmd(token *string) *cobra.Command {
	var force, noTeardown bool
	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a cluster by name. Idempotent: succeeds if already absent.",
		Long: "Delete a cluster by name. First deletes its tofu-controller Terraform " +
			"objects and waits for them to go (running destroy where they set " +
			"destroyResourcesOnDeletion), then gracefully tears down its ingress " +
			"(deletes the Ingress objects so external-dns / the tunnel controller " +
			"remove the Cloudflare records, then waits for the records to clear) so " +
			"the destroyed cluster does not orphan DNS records. --no-teardown skips " +
			"this; --force deletes anyway if teardown fails.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster := args[0]
			ctx := cmd.Context()
			client, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			if !noTeardown {
				if err := teardownCluster(ctx, cluster, *token, force); err != nil {
					return err // already rendered
				}
			}
			result, err := docore.DeleteCluster(ctx, client, cluster,
				docore.DefaultVolumeReapTimeout, docore.DefaultVolumeReapInterval)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(map[string]any{"delete": result})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&force, "force", false, "Delete even if graceful ingress teardown fails (may orphan DNS records).")
	f.BoolVar(&noTeardown, "no-teardown", false, "Skip graceful ingress teardown and destroy immediately.")
	return cmd
}

// teardownCluster runs the graceful ingress/DNS drain before a DOKS cluster is
// destroyed. A cluster that no longer exists is a no-op (delete is idempotent).
// On a teardown failure it renders the error and returns it, unless force is set
// (then it warns and lets the delete proceed).
func teardownCluster(ctx context.Context, cluster, token string, force bool) error {
	kc, err := kubeClient(ctx, cluster, "", token)
	if err != nil {
		var notFound *docore.ClusterNotFoundError
		if errors.As(err, &notFound) {
			return nil // nothing to tear down
		}
		return teardownFailed(fmt.Errorf("connecting to cluster for teardown: %w", err), force)
	}
	// The edge certificate uses its own credential, kept out of the cluster. Without
	// it the delete still proceeds; the certificate (if this cluster has one) stays
	// for `cluster audit --zone` to find.
	var certs edgecert.API
	if certToken := os.Getenv(cloudflareEnvVar); certToken != "" {
		cfc, err := cfclient.New(certToken)
		if err != nil {
			return teardownFailed(err, force)
		}
		certs = cfc
	} else {
		fmt.Fprintf(os.Stderr, "warning: $%s is not set, so this cluster's Cloudflare edge certificate (if it has one) is not deleted; "+
			"`cluster audit --zone <zone>` will report it\n", cloudflareEnvVar)
	}
	res, err := teardowncore.Run(ctx, kc, kc, newCFClient, certs, teardownTimeout, teardownInterval)
	if err != nil {
		return teardownFailed(err, force)
	}
	return render.JSON(map[string]any{"teardown": res})
}

// teardownFailed renders a teardown error and returns it to abort the delete —
// unless force is set, in which case it warns and returns nil so delete proceeds.
func teardownFailed(err error, force bool) error {
	if force {
		fmt.Fprintln(os.Stderr, "warning: ingress teardown failed, deleting anyway (--force):", err)
		return nil
	}
	render.Error(err)
	return render.ErrHandled
}

func newClusterBootstrapCmd(token *string) *cobra.Command {
	var (
		bucket, dbBucket, region, fluxVersion string
		sourceType, sourceURL, sourceRevision string
		sourceSecretRef, sourceToken          string
		sourcePath, src, baseDomain           string
		bwToken, bwProjectID, bwOrgID         string
		namespace, secretName, configMapName  string
		tlsIssuer                             string
		env                                   string
		cloudflareToken                       string
		metricsRemote                         bool
		grafanaCloud                          bool
		dolb                                  bool
		edgeCert                              bool
		edgeCertWait                          float64
	)
	cmd := &cobra.Command{
		Use:   "bootstrap <cluster>",
		Short: "Bootstrap a cluster for GitOps backups.",
		Long: "Link a versioned Spaces backup bucket + scoped credential into the " +
			"cluster, install Flux, and point it at the platform source. The DO " +
			"token stays with you and never enters the cluster; only the " +
			"bucket-scoped key is stored there. Idempotent.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster := args[0]
			ctx := cmd.Context()
			if bucket == "" {
				bucket = cluster + "-backup"
			}
			if dbBucket == "" {
				dbBucket = cluster + "-db-backup"
			}
			dnsZone, err := fluxcore.DNSZone(baseDomain)
			if err != nil {
				return render.Fail(err)
			}

			// Order the cluster's Cloudflare edge certificate first, without
			// waiting: issuance takes minutes and runs while the rest is built, and
			// this first call doubles as the token's permission probe, so a missing
			// SSL permission or a full zone fails before anything else is created.
			var (
				certAPI  edgecert.API
				certPack edgecert.Pack
			)
			if edgeCert && edgecert.Required(baseDomain, dnsZone) {
				cfc, err := certClient(cloudflareToken)
				if err != nil {
					return render.Fail(fmt.Errorf("base domain %q sits below the zone apex, so its dedicated hostnames "+
						"need an edge certificate (or pass --edge-cert=false): %w", baseDomain, err))
				}
				certAPI = cfc
				if certPack, err = edgecert.Request(ctx, certAPI, dnsZone, baseDomain); err != nil {
					return render.Fail(err)
				}
			}

			// Fetch the cluster's kubeconfig via the DO token.
			cc, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			kubeconfig, err := docore.GetKubeconfig(ctx, cc, cluster)
			if err != nil {
				return render.Fail(err)
			}
			kc, err := kube.NewFromKubeconfig([]byte(kubeconfig))
			if err != nil {
				return render.Fail(err)
			}

			// 1. Link the backup buckets + credentials into the cluster. Two
			// buckets, deliberately: Velero's holds the cluster's
			// disaster-recovery data and its key is ReadWrite on it, so a
			// database that could reach that key could delete the cluster's
			// backups. The database bucket carries its own bucket-scoped key,
			// written in the shape the CNPG barman-cloud plugin reads.
			if err := withSpaces(cmd, region, *token, func(ctx context.Context, sc *doclient.SpacesClient) error {
				store := doclient.NewCredentialStore(kc, namespace, secretName, configMapName, docore.VeleroSecretData)
				if _, err := docore.LinkAndStore(ctx, sc, store, bucket); err != nil {
					return err
				}
				dbStore := doclient.NewCredentialStore(
					kc,
					doclient.DefaultDBNamespace,
					doclient.DefaultDBSecretName,
					doclient.DefaultDBConfigMapName,
					docore.BarmanSecretData,
				)
				_, err := docore.LinkAndStore(ctx, sc, dbStore, dbBucket)
				return err
			}); err != nil {
				return err // withSpaces already rendered
			}

			// 2. Plant the ESO secret-zero (Bitwarden token); project/org scope the
			// ClusterSecretStore via cluster-vars below. All default from the bws env.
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
			if err := fluxcore.ValidateTLSIssuer(tlsIssuer); err != nil {
				return render.Fail(err)
			}
			if err := fluxcore.ProvisionESOAccessToken(ctx, kc, bwToken); err != nil {
				return render.Fail(err)
			}

			// 3. Install Flux, register the platform source (oci by default, git for
			// downstream), and apply the shared `cluster` reconcile root. The root
			// propagates the source into the source-agnostic ./flux/cluster stacks.
			st := fluxcore.SourceType(sourceType)
			if st != fluxcore.SourceOCI && st != fluxcore.SourceGit {
				return render.Fail(fmt.Errorf("--source-type must be %q or %q, got %q",
					fluxcore.SourceOCI, fluxcore.SourceGit, sourceType))
			}
			if sourceRevision == "" {
				sourceRevision = st.DefaultRevision()
			}
			if sourceURL == "" {
				sourceURL = fluxcore.DefaultSourceURL
				if st == fluxcore.SourceOCI {
					sourceURL = fluxcore.DefaultOCISourceURL
				}
			}
			vars := map[string]string{
				fluxcore.VarBaseDomain:         baseDomain,
				fluxcore.VarClusterName:        cluster,
				fluxcore.VarBitwardenOrgID:     bwOrgID,
				fluxcore.VarBitwardenProjectID: bwProjectID,
				fluxcore.VarTLSIssuer:          tlsIssuer,
				fluxcore.VarACMEServer:         fluxcore.ACMEServerURL(tlsIssuer),
				fluxcore.VarDNSZone:            dnsZone,
				fluxcore.VarStorageClass:       fluxcore.StorageClassDOKS,
				fluxcore.VarEnv:                env,
				fluxcore.VarPlatformVersion:    platformversion.Version,
				fluxcore.VarClusterType:        fluxcore.ClusterTypeDOKS,
			}
			// Per-cluster cost constants for the cost dashboard: price the cluster's
			// worker size from the DO Sizes API (compute + included transfer); storage
			// and LB come from DO's fixed rates. A pricing failure must not fail
			// bootstrap — warn and fall through with zeros so the dashboard's ${...}
			// substitution stays valid (cost panels read 0 until the next bootstrap).
			costModel, cerr := docore.ClusterCostModel(ctx, cc, cluster)
			if cerr != nil {
				fmt.Fprintf(os.Stderr,
					"warning: pricing cluster %q for the cost dashboard: %v (cost panels will read 0)\n",
					cluster, cerr)
			}
			maps.Copy(vars, fluxcore.CostVars(
				costModel.NodeHourlyUSD, costModel.NodeTransferGiB,
				costModel.BlockStorageGiBHourlyUSD, costModel.LoadBalancerHourlyUSD,
			))
			// Ingress layer. The default is the Cloudflare Tunnel controller
			// (outbound, no DO LoadBalancer — the bulk of the cluster's cost),
			// exactly as on kind; --dolb selects the LoadBalancer path instead
			// (Traefik + external-dns + the ACME issuer layer). Core owns the whole
			// branch — path/name mapping, dependency wiring, and the tlsIssuer →
			// ACME roots decision. --tls-issuer only names the Traefik default cert
			// issuer, so it is inert without --dolb: warn rather than silently drop
			// a non-default value (Cloudflare terminates TLS at the tunnel edge).
			if !dolb && tlsIssuer != fluxcore.TLSIssuerSelfSigned {
				fmt.Fprintf(os.Stderr,
					"warning: --tls-issuer %q is ignored without --dolb (the Cloudflare Tunnel terminates TLS at the edge)\n",
					tlsIssuer)
			}
			roots := []fluxcore.ReconcileRoot{
				{Name: fluxcore.ClusterRootName, Path: sourcePath, Substitute: true},
			}
			roots = append(roots, fluxcore.DOKSIngressRoots(dolb, tlsIssuer)...)
			// Opt-in remote metrics destination: a secondary in-cluster Prometheus
			// receiver + a second Alloy remote_write destination (a GC/remote
			// stand-in; on DOKS this is later repointed at Grafana Cloud).
			if metricsRemote {
				roots = append(roots, fluxcore.MetricsRemoteReconcileRoot())
			}
			// Opt-in Grafana Cloud metrics destination (the real remote; needs the
			// GRAFANA_CLOUD_ACCESS_* bws secrets). Independent of --metrics-remote.
			if grafanaCloud {
				roots = append(roots, fluxcore.GrafanaCloudReconcileRoot())
			}
			if sourceToken == "" {
				sourceToken = os.Getenv("DCTL_SOURCE_TOKEN")
			}
			res, err := fluxcore.Bootstrap(ctx, kc, kc, fluxVersion,
				fluxcore.SourceSpec{
					Type: st, Name: src, URL: sourceURL, Revision: sourceRevision,
					SecretRef: sourceSecretRef, Token: sourceToken,
				},
				vars, roots)
			if err != nil {
				return render.Fail(err)
			}

			// Hold the deploy/verify steps that follow until the certificate is
			// live, so a certificate problem fails here as a platform failure
			// rather than as a downstream TLS timeout.
			out := map[string]any{
				"cluster":        cluster,
				"bucket":         bucket,
				"db_bucket":      dbBucket,
				"flux_source":    res.Source,
				"source_kind":    res.SourceKind,
				"revision":       res.Revision,
				"kustomizations": res.Kustomizations,
			}
			if certAPI != nil {
				if certPack, err = edgecert.Wait(ctx, certAPI, dnsZone, certPack,
					time.Duration(edgeCertWait*float64(time.Second)), edgeCertInterval); err != nil {
					return render.Fail(err)
				}
				out["edge_cert"] = certPack
			}
			return render.JSON(out)
		},
	}
	f := cmd.Flags()
	f.StringVar(&bucket, "bucket", "", "Backup bucket name (default <cluster>-backup).")
	f.StringVar(&dbBucket, "db-bucket", "",
		"Database-backup bucket name (default <cluster>-db-backup). Its scoped key is "+
			"stored in "+doclient.DefaultDBNamespace+" as "+doclient.DefaultDBSecretName+
			" for CNPG ObjectStores; separate from the Velero bucket by design.")
	f.StringVar(&region, "region", "", "Spaces region (defaults to $DIGITALOCEAN_SPACES_REGION / nyc3).")
	f.StringVar(&fluxVersion, "flux-version", fluxcore.DefaultFluxVersion, "Flux distribution version (exact or semver range) for the FluxInstance; must be one the pinned Flux Operator ships.")
	f.StringVar(&sourceType, "source-type", string(fluxcore.DefaultSourceType), `GitOps source type: "oci" or "git".`)
	f.StringVar(&sourceURL, "source-url", "", "URL of the GitOps source (default: the OCI/git URL for --source-type).")
	f.StringVar(&sourceRevision, "source-revision", "", `Source revision to track (default: "latest" for oci, "master" for git).`)
	f.StringVar(&sourceSecretRef, "source-secret-ref", "",
		"Name of an existing Secret in flux-system the GitOps source authenticates with (with --source-token, the name to mint instead).")
	f.StringVar(&sourceToken, "source-token", "",
		"Access token to mint the GitOps source credential from, for a private source repo/registry (default $DCTL_SOURCE_TOKEN).")
	f.StringVar(&sourcePath, "source-path", fluxcore.DefaultSourcePath, "Path within the source that Flux reconciles.")
	f.StringVar(&src, "source-name", fluxcore.DefaultSourceName, "Name of the Flux source and reconcile root.")
	f.StringVar(&baseDomain, "base-domain", "", "Cluster ingress FQDN (${base_domain} in cluster-vars). Required.")
	_ = cmd.MarkFlagRequired("base-domain")
	f.StringVar(&tlsIssuer, "tls-issuer", fluxcore.TLSIssuerSelfSigned,
		`cert-manager ClusterIssuer for the Traefik default cert (only with --dolb): "selfsigned" (Cloudflare Full), "letsencrypt" (Full strict, DNS-01), or "staging" (Let's Encrypt staging CA, DNS-01).`)
	f.BoolVar(&dolb, "dolb", false,
		"Use a DO LoadBalancer ingress (Traefik + external-dns) instead of the default Cloudflare Tunnel. Adds LoadBalancer cost.")
	f.BoolVar(&metricsRemote, "metrics-remote", false,
		"Deploy a secondary in-cluster Prometheus receiver and forward metrics to it (a remote/Grafana-Cloud stand-in for measuring active series + DPM).")
	f.BoolVar(&grafanaCloud, "grafana-cloud", false,
		"Forward a curated metrics subset to Grafana Cloud (needs the GRAFANA_CLOUD_ACCESS_{URL,USER,TOKEN} bws secrets). The real remote; not for preview.")
	f.BoolVar(&edgeCert, "edge-cert", true,
		"Order a Cloudflare edge certificate for *.<base-domain> when the base domain is below the zone apex "+
			"(so dedicated hostnames <app>.<base-domain> get TLS). Needs a token with SSL and Certificates edit "+
			"permission. Skipped when the base domain is the apex.")
	f.Float64Var(&edgeCertWait, "edge-cert-timeout", edgeCertTimeout.Seconds(),
		"Seconds to wait for the edge certificate to become active.")
	f.StringVar(&cloudflareToken, "cloudflare-token", "",
		"Cloudflare token with SSL and Certificates edit permission, for the edge certificate (default $"+cloudflareEnvVar+").")
	f.StringVar(&env, "env", "prod",
		"Deployment environment label (${env}) applied to metrics sent to a shared remote stack, alongside the cluster name.")
	f.StringVar(&bwToken, "bitwarden-token", "", "Bitwarden machine-account token for the ESO secret-zero (default $BWS_ACCESS_TOKEN).")
	f.StringVar(&bwProjectID, "bitwarden-project-id", "", "Bitwarden project ID for the ClusterSecretStore (default $BWS_PROJECT_ID).")
	f.StringVar(&bwOrgID, "bitwarden-org-id", "", "Bitwarden organization ID for the ClusterSecretStore (default $BWS_ORGANIZATION_ID).")
	f.StringVar(&namespace, "namespace", "velero", "Namespace for the credential Secret and coordinates ConfigMap (where Velero runs); created if absent.")
	f.StringVar(&secretName, "secret-name", "", "Credential Secret name (default "+doclient.DefaultSecretName+").")
	f.StringVar(&configMapName, "configmap-name", "", "Coordinates ConfigMap name (default "+doclient.DefaultConfigMapName+").")
	return cmd
}

func newClusterAuditCmd(token *string) *cobra.Command {
	var (
		zones           []string
		cloudflareToken string
		prune           bool
		pruneGrace      time.Duration
	)
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Audit the account for Volumes/Snapshots/LoadBalancers orphaned from every live cluster.",
		Long: "List every DO Volume, Volume Snapshot, and LoadBalancer account-wide and " +
			"report whichever belong to no currently-live cluster. `cluster delete` " +
			"already reaps a cluster's own associated resources on teardown, so this " +
			"catches what that doesn't cover: a process killed between create and a " +
			"later delete, or a resource created outside dctl entirely. With --zone it " +
			"also reports per-cluster Cloudflare edge certificates whose cluster is gone " +
			"(a failed, --force or --no-teardown delete); --prune-edge-certs deletes those " +
			"(only those, and only once older than --prune-grace and still clusterless " +
			"on a re-check), marking each certificate's outcome in the report. Volumes, " +
			"Snapshots and LoadBalancers are only ever reported. Exits non-zero when " +
			"drift is left over, so a scheduled job can gate on it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if prune && len(zones) == 0 {
				return render.Fail(errors.New("--prune-edge-certs needs at least one --zone"))
			}
			client, err := doclient.NewClusterClient(*token)
			if err != nil {
				return render.Fail(err)
			}
			report, ok, err := docore.AuditDrift(cmd.Context(), client)
			if err != nil {
				return render.Fail(err)
			}
			if len(zones) > 0 {
				cfc, err := certClient(cloudflareToken)
				if err != nil {
					return render.Fail(fmt.Errorf("--zone needs a Cloudflare certificate token: %w", err))
				}
				live, err := docore.ListClusters(cmd.Context(), client)
				if err != nil {
					return render.Fail(err)
				}
				if report.OrphanedEdgeCerts, err = docore.AuditEdgeCerts(cmd.Context(), cfc, zones, live); err != nil {
					return render.Fail(err)
				}
				if prune {
					report.OrphanedEdgeCerts = docore.PruneEdgeCerts(cmd.Context(), cfc, client,
						report.OrphanedEdgeCerts, pruneGrace, time.Now())
				}
				ok = report.Empty()
			}
			if err := render.JSON(report); err != nil {
				return err
			}
			// The report is already printed; a non-empty one is a non-zero exit
			// without re-printing (mirrors `flux kustomization verify`).
			if !ok {
				return render.ErrHandled
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&zones, "zone", nil,
		"A Cloudflare zone to audit for orphaned per-cluster edge certificates; repeatable.")
	cmd.Flags().StringVar(&cloudflareToken, "cloudflare-token", "",
		"Cloudflare API token for --zone (default $"+cloudflareEnvVar+"); --prune-edge-certs needs SSL and Certificates edit permission.")
	cmd.Flags().BoolVar(&prune, "prune-edge-certs", false,
		"Delete the orphaned per-cluster edge certificates --zone reports (never a shared or a live cluster's certificate).")
	cmd.Flags().DurationVar(&pruneGrace, "prune-grace", docore.DefaultPruneGrace,
		"Minimum age of an orphaned edge certificate before --prune-edge-certs deletes it (protects certificates ordered without a cluster, e.g. the CI drill).")
	return cmd
}
