// Package flux holds the `flux` command group: compose GitOps sources and
// kustomizations on a cluster, written through client-go. The group is
// provider-agnostic (works on any kubeconfig, kind or DOKS); to target a DOKS
// cluster, fetch its kubeconfig first with `dctl do cluster connect`.
package flux

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	gitclient "github.com/dantofa/platform/internal/clients/git"
	"github.com/dantofa/platform/internal/clients/kube"
	fluxcore "github.com/dantofa/platform/internal/core/flux"
	"github.com/dantofa/platform/internal/render"
)

// NewCmd builds the `flux` resource group. A persistent --kubeconfig selects
// the target cluster (empty defers to $KUBECONFIG / ~/.kube/config).
func NewCmd() *cobra.Command {
	var kubeconfig string
	flux := &cobra.Command{
		Use:          "flux",
		Short:        "Compose Flux GitOps sources and kustomizations on a cluster.",
		SilenceUsage: true,
	}
	flux.PersistentFlags().StringVar(&kubeconfig, "kubeconfig", "",
		"Kubeconfig path (defaults to $KUBECONFIG / ~/.kube/config).")
	flux.AddCommand(newSourceCmd(&kubeconfig), newKustomizationCmd(&kubeconfig))
	return flux
}

func newSourceCmd(kubeconfig *string) *cobra.Command {
	source := &cobra.Command{
		Use:   "source",
		Short: "Manage Flux sources (oci or git).",
	}
	source.AddCommand(newSourceCreateCmd(kubeconfig), newSourceDeleteCmd(kubeconfig))
	return source
}

// parseSourceType validates a --source-type flag against the two supported
// kinds. Shared by the source create/delete commands.
func parseSourceType(v string) (fluxcore.SourceType, error) {
	st := fluxcore.SourceType(v)
	if st != fluxcore.SourceOCI && st != fluxcore.SourceGit {
		return "", fmt.Errorf("--type must be %q or %q, got %q",
			fluxcore.SourceOCI, fluxcore.SourceGit, v)
	}
	return st, nil
}

func newSourceCreateCmd(kubeconfig *string) *cobra.Command {
	var url, sourceType, revision, commit, secretRef, token, username string
	var insecure bool
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create or update an OCIRepository or GitRepository source. Idempotent.",
		Long: "Create or update a Flux source. A private repository or registry needs " +
			"a credential: --secret-ref references one that already exists in " +
			"flux-system, and --token mints it (HTTPS basic auth for git, an image " +
			"pull secret for oci) as part of this command. An SSH deploy key must be " +
			"created out of band (`flux create secret git`) and referenced with " +
			"--secret-ref.\n\n" +
			"The auth flags are declarative like every other flag here: this command " +
			"rewrites the whole source, so a later call that omits them leaves the " +
			"source unauthenticated. Pass them every time.\n\n" +
			"For a git source, omit --url to point it at the repository you are in: " +
			"--url and (unless given) --revision are inferred -- under GitHub Actions from " +
			"the environment (the PR head branch on pull_request events, never the merge " +
			"ref), otherwise from the checkout's origin remote and current branch -- and " +
			"printed to stderr. With --url given, --revision keeps its default.\n\n" +
			"--commit pins a git source to one commit (ref.commit) instead of tracking a " +
			"branch: an immutable source, e.g. for a component at a released revision.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := parseSourceType(sourceType)
			if err != nil {
				return render.Fail(err)
			}
			if commit != "" && url == "" {
				return render.Fail(errors.New("--commit needs --url: an inferred source tracks the current branch"))
			}
			if url == "" {
				if st != fluxcore.SourceGit {
					return render.Fail(fmt.Errorf("--url is required for --type %q", st))
				}
				// A git source with no --url is this repository: infer it.
				inferred, err := fluxcore.InferGitSource(cmd.Context(), os.Getenv, gitclient.New(), url, revision)
				if err != nil {
					return render.Fail(err)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "inferred --url %s (from %s)\n", inferred.URL, inferred.URLFrom)
				if inferred.RevisionFrom != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "inferred --revision %s (from %s)\n", inferred.Revision, inferred.RevisionFrom)
				}
				url, revision = inferred.URL, inferred.Revision
			}
			if revision == "" {
				revision = st.DefaultRevision()
			}
			if token == "" {
				token = os.Getenv("DCTL_SOURCE_TOKEN")
			}
			spec := fluxcore.SourceSpec{
				Type: st, Name: args[0], URL: url, Revision: revision, Commit: commit, Insecure: insecure,
				SecretRef: secretRef, Token: token, Username: username,
			}
			kc, err := kube.NewFromPath(*kubeconfig)
			if err != nil {
				return render.Fail(err)
			}
			res, err := fluxcore.AddSource(cmd.Context(), kc, kc, spec)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(res)
		},
	}
	f := cmd.Flags()
	f.StringVar(&url, "url", "", "URL of the source (oci://... or a git URL). Git only: omit to infer this repository's URL and revision.")
	f.StringVar(&sourceType, "type", string(fluxcore.DefaultSourceType), `Source type: "oci" or "git".`)
	f.StringVar(&revision, "revision", "", `Revision to track: an OCI tag or git branch (default: "latest" for oci, "master" for git).`)
	f.StringVar(&commit, "commit", "", "Git only: pin the source to this full commit SHA instead of tracking --revision as a branch.")
	f.BoolVar(&insecure, "insecure", false, "Allow a plain-HTTP OCI registry (the in-cluster kind registry).")
	f.StringVar(&secretRef, "secret-ref", "",
		"Name of an existing Secret in flux-system to authenticate with (with --token, the name to mint instead; default \"<name>-auth\").")
	f.StringVar(&token, "token", "",
		"Access token to mint the source credential from, e.g. a forge PAT (default $DCTL_SOURCE_TOKEN).")
	f.StringVar(&username, "username", "",
		"Basic-auth username paired with --token (default \"git\", which forges ignore for a PAT).")
	return cmd
}

func newSourceDeleteCmd(kubeconfig *string) *cobra.Command {
	var sourceType string
	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete an OCIRepository or GitRepository source.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := parseSourceType(sourceType)
			if err != nil {
				return render.Fail(err)
			}
			kc, err := kube.NewFromPath(*kubeconfig)
			if err != nil {
				return render.Fail(err)
			}
			if err := fluxcore.RemoveSource(cmd.Context(), kc, st, args[0]); err != nil {
				return render.Fail(err)
			}
			return render.JSON(map[string]string{"deleted_source": args[0]})
		},
	}
	cmd.Flags().StringVar(&sourceType, "type", string(fluxcore.DefaultSourceType), `Source type: "oci" or "git".`)
	return cmd
}

func newKustomizationCmd(kubeconfig *string) *cobra.Command {
	ks := &cobra.Command{
		Use:     "kustomization",
		Aliases: []string{"ks"},
		Short:   "Manage Flux Kustomizations.",
	}
	ks.AddCommand(
		newKustomizationCreateCmd(kubeconfig),
		newKustomizationDeleteCmd(kubeconfig),
		newKustomizationListCmd(kubeconfig),
		newKustomizationVerifyCmd(kubeconfig),
	)
	return ks
}

func newKustomizationListCmd(kubeconfig *string) *cobra.Command {
	var namespace string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List Flux Kustomizations with their reconciliation status.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			kc, err := kube.NewFromPath(*kubeconfig)
			if err != nil {
				return render.Fail(err)
			}
			statuses, err := fluxcore.ListKustomizations(cmd.Context(), kc, namespace)
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(statuses)
		},
	}
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "",
		"Limit to one namespace (default: all namespaces).")
	return cmd
}

func newKustomizationVerifyCmd(kubeconfig *string) *cobra.Command {
	var (
		namespace string
		wait      bool
		timeout   time.Duration
	)
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Gate on Flux Kustomizations: exit non-zero unless all are reconciled.",
		Long: "Print each Kustomization with its reconciliation status (same output " +
			"as `list`) and exit non-zero unless every one is reconciled — so it can " +
			"gate CI after a bootstrap/apply. --wait polls until they converge.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			kc, err := kube.NewFromPath(*kubeconfig)
			if err != nil {
				return render.Fail(err)
			}
			var (
				statuses []fluxcore.KustomizationStatus
				ok       bool
			)
			if wait {
				statuses, ok, err = fluxcore.VerifyKustomizationsWait(cmd.Context(), kc, kc, namespace, timeout, 5*time.Second)
			} else {
				statuses, ok, err = fluxcore.VerifyKustomizations(cmd.Context(), kc, namespace)
			}
			if err != nil {
				return render.Fail(err)
			}
			if err := render.JSON(statuses); err != nil {
				return err
			}
			// Gate: the list is already printed; a not-ready result is a non-zero
			// exit without re-printing.
			if !ok {
				return render.ErrHandled
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&namespace, "namespace", "n", "",
		"Limit to one namespace (default: all namespaces).")
	f.BoolVar(&wait, "wait", false, "Poll until every Kustomization is reconciled or --timeout elapses.")
	f.DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum time to wait with --wait.")
	return cmd
}

func newKustomizationCreateCmd(kubeconfig *string) *cobra.Command {
	var source, path, sourceType string
	var dependsOn, sets []string
	var substitute bool
	var timeout, retryInterval time.Duration
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create or update a Kustomization. Idempotent.",
		Long: "Create or update a Kustomization reconciling a path from a source. " +
			"--type selects the source kind (oci/git); point --source at another " +
			"source (or reuse the same name) to repoint the base kustomization away " +
			"from the platform source. A downstream project layers its own payload " +
			"with this: register the source (`flux source create`), then reconcile " +
			"its manifests here, using --substitute to resolve ${base_domain} and " +
			"other cluster-vars, and --depends-on ingress to apply after the platform " +
			"ingress is up. --set name=value adds an inline substitution " +
			"(postBuild.substitute, taking precedence over cluster-vars); like every flag " +
			"here it is declarative, so a later call without it drops the value.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := parseSourceType(sourceType)
			if err != nil {
				return render.Fail(err)
			}
			vars, err := fluxcore.ParseVarAssignments(sets)
			if err != nil {
				return render.Fail(err)
			}
			kc, err := kube.NewFromPath(*kubeconfig)
			if err != nil {
				return render.Fail(err)
			}
			res, err := fluxcore.AddKustomization(cmd.Context(), kc,
				fluxcore.KustomizationSpec{
					Type: st, Name: args[0], Source: source, Path: path,
					DependsOn: dependsOn, Substitute: substitute, Vars: vars,
					Timeout: timeout, RetryInterval: retryInterval,
				})
			if err != nil {
				return render.Fail(err)
			}
			return render.JSON(res)
		},
	}
	f := cmd.Flags()
	f.StringVar(&sourceType, "type", string(fluxcore.DefaultSourceType), `Source kind to reference: "oci" or "git".`)
	f.StringVar(&source, "source", fluxcore.DefaultSourceName, "Source name to reconcile from.")
	f.StringVar(&path, "path", fluxcore.DefaultSourcePath, "Path within the source to reconcile.")
	f.BoolVar(&substitute, "substitute", false, "Resolve ${...} tokens in the manifests from the cluster-vars ConfigMap (postBuild.substituteFrom).")
	f.StringSliceVar(&dependsOn, "depends-on", nil, "Other Kustomization name(s) in flux-system to wait for before applying (repeatable/comma-separated).")
	f.StringArrayVar(&sets, "set", nil, "Inline substitution name=value (postBuild.substitute; repeatable).")
	f.DurationVar(&timeout, "timeout", 0, "How long Flux waits for the applied objects to become ready (default: Flux's, the interval).")
	f.DurationVar(&retryInterval, "retry-interval", 0, "How soon Flux retries after a failed reconcile (default: Flux's, the interval).")
	return cmd
}

func newKustomizationDeleteCmd(kubeconfig *string) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a Kustomization.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kc, err := kube.NewFromPath(*kubeconfig)
			if err != nil {
				return render.Fail(err)
			}
			if err := fluxcore.RemoveKustomization(cmd.Context(), kc, args[0]); err != nil {
				return render.Fail(err)
			}
			return render.JSON(map[string]string{"deleted_kustomization": args[0]})
		},
	}
}
