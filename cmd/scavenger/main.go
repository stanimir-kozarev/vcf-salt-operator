/*
SPDX-License-Identifier: MIT-0
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
	"github.com/stanimir-kozarev/vcf-salt-operator/internal/raasconn"
	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

const defaultDryRun = true

type saltClientFactory func(
	raasURL, username, password, masterID string,
	skipTLSVerify bool,
	caBundle string,
	log logr.Logger,
) salt.Client

func main() {
	var dryRun bool
	var defaultConnection raasconn.Default
	var excludeMinions string

	flag.BoolVar(&dryRun, "dry-run", defaultDryRun,
		"Report stale keys without deleting them. Pass --dry-run=false to actually delete")
	flag.StringVar(&defaultConnection.SecretName, raasconn.DefaultConnectionFlag, "",
		"Secret in the scavenger's namespace holding the default RaaS connection, as for the operator")
	flag.StringVar(&defaultConnection.CredentialFile, raasconn.CredentialFileFlag, "",
		"JSON file with the username and password of the default RaaS connection, as for the operator")
	flag.StringVar(&defaultConnection.Namespace, "default-connection-namespace", os.Getenv("POD_NAMESPACE"),
		"Namespace of the default connection Secret. Defaults to the POD_NAMESPACE environment variable.")
	flag.Func(raasconn.TenantSecretsFlag, "Comma-separated platform connection Secrets, as for the operator",
		func(v string) error { defaultConnection.TenantSecrets = raasconn.ParseList(v); return nil })
	flag.StringVar(&excludeMinions, "exclude-minions", "",
		"Comma-separated glob patterns of minion IDs never scavenged, such as the master's own minion and "+
			"any minion that is not a VM, for example saltmaster,infra-*")
	flag.Parse()

	logf.SetLogger(zap.New())
	log := logf.Log.WithName("scavenger")

	exclude := splitList(excludeMinions)
	for _, pattern := range exclude {
		if _, err := path.Match(pattern, ""); err != nil {
			log.Error(err, "Invalid --exclude-minions pattern", "pattern", pattern)
			os.Exit(1)
		}
	}
	log.Info("Excluded minions", "patterns", exclude)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	k8sClient, err := buildClient()
	if err != nil {
		log.Error(err, "Could not build Kubernetes client")
		os.Exit(1)
	}

	if dryRun {
		log.Info("Running in dry-run mode, no keys will be deleted")
	}

	newSaltClient := func(
		raasURL, username, password, masterID string, skipTLS bool, caBundle string, log logr.Logger,
	) salt.Client {
		return salt.NewRaaSClient(raasURL, username, password, masterID, skipTLS, caBundle, log)
	}
	if err := scavenge(ctx, k8sClient, dryRun, exclude, defaultConnection, newSaltClient); err != nil {
		log.Error(err, "Scavenge run failed")
		os.Exit(1)
	}
	log.Info("Scavenge complete")
}

func buildClient() (client.Client, error) {
	restCfg, err := ctrlconfig.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("build rest config: %w", err)
	}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		return nil, err
	}

	return client.New(restCfg, client.Options{Scheme: s})
}

type raasGroup struct {
	conn       *raasconn.Connection
	namespaces []string
}

func scavenge(
	ctx context.Context,
	k8sClient client.Client,
	dryRun bool,
	exclude []string,
	defaultConnection raasconn.Default,
	newSaltClient saltClientFactory,
) error {
	log := logf.FromContext(ctx).WithName("scavenge")

	cfgList := &saltv1alpha1.SaltKeyConfigList{}
	if err := k8sClient.List(ctx, cfgList); err != nil {
		return fmt.Errorf("list SaltKeyConfigs: %w", err)
	}

	groups := make(map[string]*raasGroup)
	for i := range cfgList.Items {
		cfg := &cfgList.Items[i]
		if !cfg.IsReady() {
			log.Info("Skipping unready SaltKeyConfig", "namespace", cfg.Namespace, "name", cfg.Name)
			continue
		}
		conn, err := raasconn.Resolve(ctx, k8sClient, cfg, defaultConnection)
		if err != nil {
			log.Error(err, "Skipping SaltKeyConfig whose RaaS connection does not resolve",
				"namespace", cfg.Namespace, "name", cfg.Name)
			continue
		}
		key := conn.URL + " " + conn.MasterID
		g, ok := groups[key]
		if !ok {
			g = &raasGroup{conn: conn}
			groups[key] = g
		}
		g.namespaces = append(g.namespaces, cfg.Namespace)
	}

	var failed []error
	for key, g := range groups {
		if err := scavengeRaasGroup(ctx, k8sClient, g, dryRun, exclude, newSaltClient); err != nil {
			log.Error(err, "Failed to scavenge RaaS group", "raasURL", g.conn.URL, "masterID", g.conn.MasterID)
			failed = append(failed, fmt.Errorf("RaaS group %s: %w", key, err))
		}
	}
	return errors.Join(failed...)
}

func scavengeRaasGroup(
	ctx context.Context,
	k8sClient client.Client,
	g *raasGroup,
	dryRun bool,
	exclude []string,
	newSaltClient saltClientFactory,
) error {
	conn := g.conn
	log := logf.FromContext(ctx).WithValues("raasURL", conn.URL, "namespaces", g.namespaces)

	saltClient := newSaltClient(
		conn.URL, conn.Username, conn.Password,
		conn.MasterID, conn.SkipTLSVerify, conn.CABundle, log.WithName("raas"),
	)

	if err := saltClient.Login(ctx); err != nil {
		return fmt.Errorf("login to RaaS: %w", err)
	}

	acceptedKeys, err := saltClient.ListAcceptedKeys(ctx)
	if err != nil {
		return fmt.Errorf("list accepted keys: %w", err)
	}
	if len(acceptedKeys) == 0 {
		log.Info("No accepted keys found in RaaS")
		return nil
	}

	liveMinions := make(map[string]bool)
	for _, ns := range g.namespaces {
		nsMinions, err := liveVMMinionIDs(ctx, k8sClient, ns)
		if err != nil {
			return fmt.Errorf("list live VMs in namespace %s: %w", ns, err)
		}
		for id := range nsMinions {
			liveMinions[id] = true
		}
	}

	deleted, stale, excluded := 0, 0, 0
	denied := false
	for _, key := range acceptedKeys {
		if liveMinions[key] {
			continue
		}
		if matchesAny(exclude, key) {
			excluded++
			continue
		}
		stale++
		if dryRun {
			log.Error(nil, "Accepted key has no correlated VM, not deleting in dry-run mode", "minionID", key)
			continue
		}
		if denied {
			log.Error(nil, "Accepted key has no correlated VM, not deleting without the wheel permission",
				"minionID", key)
			continue
		}
		log.Error(nil, "Accepted key has no correlated VM, deleting", "minionID", key)
		if _, err := saltClient.DeleteKey(ctx, key); errors.Is(err, salt.ErrPermissionDenied) {
			denied = true
			log.Error(err, "The RaaS account may not delete keys. Deleting stale keys needs a role with "+
				"cmd-wheel-run, such as the broader operator role. Reporting the remaining stale keys "+
				"without deleting them", "minionID", key)
		} else if err != nil {
			log.Error(err, "Could not delete stale key, continuing", "minionID", key)
		} else {
			log.Info("Deleted stale Salt key", "minionID", key)
			deleted++
		}
	}

	log.Info("RaaS group scavenge complete",
		"acceptedKeys", len(acceptedKeys),
		"liveVMs", len(liveMinions),
		"excluded", excluded,
		"staleFound", stale,
		"deleted", deleted,
		"deletePermissionDenied", denied,
	)
	return nil
}

func matchesAny(patterns []string, minionID string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, minionID); ok {
			return true
		}
	}
	return false
}

func splitList(v string) []string {
	var out []string
	for item := range strings.SplitSeq(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func liveVMMinionIDs(ctx context.Context, k8sClient client.Client, namespace string) (map[string]bool, error) {
	list := &saltv1alpha1.SaltMinionList{}
	if err := k8sClient.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(list.Items))
	for _, m := range list.Items {
		if m.Status.MinionID != "" && m.DeletionTimestamp.IsZero() {
			result[m.Status.MinionID] = true
		}
	}
	return result, nil
}
