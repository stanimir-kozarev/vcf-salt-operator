package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
	saltcontent "github.com/stanimir-kozarev/vcf-salt-operator/salt"
)

type raas interface {
	RolePerms(ctx context.Context, role string) ([]string, error)
	FindJob(ctx context.Context, name string) (*salt.Job, error)
	SaveOperatorJob(ctx context.Context, jobUUID, fun string) (string, error)
	SaveJobAccess(ctx context.Context, jobUUID string, access map[string]map[string]bool) error
	Cluster(ctx context.Context) (string, error)
	SaveKeyRunnerJob(ctx context.Context, jobUUID, fun, cluster string) (string, error)
	ProbeKeyRunner(ctx context.Context, fun string) (string, error)
	LoadedKeyRunnerDigest(ctx context.Context) (string, error)
	FileContents(ctx context.Context, saltenv, path string) (string, bool, error)
	SaveFile(ctx context.Context, saltenv, path, contents string, exists bool) error
	MasterPublicKey(ctx context.Context) (string, error)
	Schedules(ctx context.Context) ([]salt.Schedule, error)
}

type options struct {
	role   string
	check  bool
	keys   bool
	upload bool
}

var errProblems = errors.New("the operator's RaaS setup needs repair, see the lines above")

func main() {
	var (
		url      = flag.String("url", "", "RaaS base URL, for example https://raas.corp")
		user     = flag.String("user", "", "RaaS administrator username")
		role     = flag.String("role", "vcf-salt-operator", "RaaS role of the operator's account")
		masterID = flag.String("master-id", "", "Salt master ID, as in the operator's RaaS connection. "+
			"Sets up the key runner jobs for that master and prints its public key")
		upload = flag.Bool("upload-runner", false,
			"Store the key runner and the key proof module in the RaaS file server, "+
				"for a master without the Ops team's Git repository")
		check    = flag.Bool("check", false, "Only report what is missing or wrong, change nothing")
		insecure = flag.Bool("insecure-skip-tls-verify", false, "Skip RaaS certificate verification")
		caBundle = flag.String("ca-bundle", "", "PEM file of the CA that signed the RaaS certificate")
	)
	flag.Parse()
	password := os.Getenv("RAAS_PASSWORD")
	if *url == "" || *user == "" || password == "" {
		fmt.Fprintln(os.Stderr, "Error: -url, -user and the RAAS_PASSWORD environment variable are required")
		flag.Usage()
		os.Exit(2)
	}
	if *upload && *masterID == "" {
		fmt.Fprintln(os.Stderr, "Error: -upload-runner needs -master-id")
		os.Exit(2)
	}
	var bundle []byte
	if *caBundle != "" {
		var err error
		if bundle, err = os.ReadFile(*caBundle); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(2)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := salt.NewRaaSClient(*url, *user, password, *masterID, *insecure, string(bundle), logr.Discard())
	if err := client.Login(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(2)
	}
	o := options{role: *role, check: *check, keys: *masterID != "", upload: *upload}
	switch err := setup(ctx, client, o, os.Stdout); {
	case errors.Is(err, errProblems):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	case err != nil:
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(2)
	}
}

func say(out io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(out, format, a...)
}

type jobSpec struct {
	name     string
	mismatch func(*salt.Job) string
	save     func(ctx context.Context, jobUUID string) (string, error)
}

func setup(ctx context.Context, r raas, o options, out io.Writer) error {
	perms, err := r.RolePerms(ctx, o.role)
	if err != nil {
		return fmt.Errorf("role %q: %w", o.role, err)
	}
	if slices.Contains(perms, "job-write") {
		say(out, "role %s still holds job-write, which the operator no longer needs\n", o.role)
	}
	for _, p := range []string{"cmd-wheel-run", "cmd-runner-run"} {
		if o.keys && slices.Contains(perms, p) {
			say(out, "role %s holds %s, which preseed no longer needs, "+
				"only discovery mode and the scavenger's delete mode do\n", o.role, p)
		}
	}
	var specs []jobSpec
	for _, fun := range salt.OperatorJobFuns {
		specs = append(specs, jobSpec{
			name:     salt.OperatorJobName(fun),
			mismatch: func(j *salt.Job) string { return j.Mismatch(fun) },
			save:     func(ctx context.Context, id string) (string, error) { return r.SaveOperatorJob(ctx, id, fun) },
		})
	}
	if o.keys {
		cluster, err := r.Cluster(ctx)
		if err != nil {
			return err
		}
		for _, fun := range salt.KeyRunnerFuns {
			specs = append(specs, jobSpec{
				name:     salt.KeyRunnerJobName(fun, cluster),
				mismatch: func(j *salt.Job) string { return j.RunnerMismatch(fun, cluster) },
				save: func(ctx context.Context, id string) (string, error) {
					return r.SaveKeyRunnerJob(ctx, id, fun, cluster)
				},
			})
		}
	}
	problems, err := checkSchedules(ctx, r, out)
	if err != nil {
		return err
	}
	for _, spec := range specs {
		found, err := setupJob(ctx, r, o, spec, out)
		if err != nil {
			return err
		}
		problems = problems || found
	}
	if o.keys {
		found, err := setupRunner(ctx, r, o, out)
		if err != nil {
			return err
		}
		problems = problems || found
		pub, err := r.MasterPublicKey(ctx)
		if err != nil {
			return fmt.Errorf("master public key: %w", err)
		}
		say(out, "master public key, for raas.connection.masterPublicKey or raasMasterPublicKey:\n%s", pub)
		if !strings.HasSuffix(pub, "\n") {
			say(out, "\n")
		}
	} else {
		say(out, "no -master-id given, the key runner jobs were not checked\n")
	}
	if problems {
		return errProblems
	}
	return nil
}

func checkSchedules(ctx context.Context, r raas, out io.Writer) (bool, error) {
	schedules, err := r.Schedules(ctx)
	if err != nil {
		return false, err
	}
	found := false
	for _, s := range schedules {
		if strings.HasPrefix(s.JobName, salt.OperatorJobPrefix) {
			say(out, "schedule %q (%s) runs the operator's job %s: the operator never schedules jobs, and a "+
				"schedule keeps firing as its owner after a password rotation, so remove it and find who saved it\n",
				s.Name, s.UUID, s.JobName)
			found = true
		}
	}
	return found, nil
}

func setupFile(ctx context.Context, r raas, o options, out io.Writer, file, content, what string) (bool, error) {
	path := saltcontent.KeyRunnerSaltenv + ":" + file
	stored, exists, err := r.FileContents(ctx, saltcontent.KeyRunnerSaltenv, file)
	if err != nil {
		return false, err
	}
	if !o.upload && exists && stored != content {
		say(out, "RaaS file %s: DIFFERS from this raas-setup's %s, update it with -upload-runner "+
			"or delete it when the master reads the %s from the Ops repository\n", path, what, what)
		return true, nil
	}
	if !o.upload {
		return false, nil
	}
	switch {
	case exists && stored == content:
		say(out, "RaaS file %s: ok\n", path)
	case o.check && exists:
		say(out, "RaaS file %s: OUTDATED\n", path)
		return true, nil
	case o.check:
		say(out, "RaaS file %s: MISSING\n", path)
		return true, nil
	default:
		if err := r.SaveFile(ctx, saltcontent.KeyRunnerSaltenv, file, content, exists); err != nil {
			return false, fmt.Errorf("store %s: %w", path, err)
		}
		say(out, "RaaS file %s: stored\n", path)
	}
	return false, nil
}

func setupRunner(ctx context.Context, r raas, o options, out io.Writer) (bool, error) {
	problems, err := setupFile(ctx, r, o, out, saltcontent.KeyRunnerPath, saltcontent.KeyRunner, "runner")
	if err != nil {
		return false, err
	}
	moduleProblem, err := setupFile(ctx, r, o, out, saltcontent.KeyModulePath, saltcontent.KeyModule, "key proof module")
	if err != nil {
		return false, err
	}
	problems = problems || moduleProblem
	loaded := true
	for _, fun := range salt.KeyRunnerFuns {
		text, err := r.ProbeKeyRunner(ctx, fun)
		if err != nil {
			return false, fmt.Errorf("probe %s: %w", fun, err)
		}
		if strings.Contains(text, "invalid minion id") {
			say(out, "runner %s: loaded on the master\n", fun)
			continue
		}
		if text == "" {
			say(out, "runner %s: no answer from the master within %s\n", fun, salt.KeyRunnerProbeTimeout)
		} else {
			say(out, "runner %s: the master answered: %s\n", fun, text)
		}
		say(out, "runner %s: NOT LOADED, deliver _runners/vcf_keys.py through the Ops repository or -upload-runner, "+
			"then on the master: salt-run fileserver.clear_file_list_cache and salt-run saltutil.sync_runners. "+
			"The runner needs Salt 3008 or later on the master\n", fun)
		problems, loaded = true, false
	}
	if !loaded {
		return true, nil
	}
	want := sha256.Sum256([]byte(saltcontent.KeyRunner))
	got, err := r.LoadedKeyRunnerDigest(ctx)
	switch {
	case err != nil:
		say(out, "runner vcf_keys.py on the master: content not read: %v\n", err)
		problems = true
	case got == hex.EncodeToString(want[:]):
		say(out, "runner vcf_keys.py on the master: same as this raas-setup's, sha256 %s\n", got)
	default:
		say(out, "runner vcf_keys.py on the master: DIFFERS, sha256 %s, this raas-setup's is %s. "+
			"After an upgrade the master still runs the earlier release's runner until it syncs: deliver this "+
			"release's runner, then on the master run salt-run fileserver.clear_file_list_cache and "+
			"salt-run saltutil.sync_runners, and check again. If it still differs, someone changed the runner: "+
			"follow \"Respond to a changed key runner\" in the README\n", got, hex.EncodeToString(want[:]))
		problems = true
	}
	return problems, nil
}

func setupJob(ctx context.Context, r raas, o options, spec jobSpec, out io.Writer) (bool, error) {
	name := spec.name
	job, err := r.FindJob(ctx, name)
	if err != nil {
		return false, err
	}
	var access map[string]map[string]bool
	switch {
	case job == nil && o.check:
		say(out, "%s: MISSING\n", name)
		return true, nil
	case job == nil:
		id, err := spec.save(ctx, "")
		if err != nil {
			return false, fmt.Errorf("create %s: %w", name, err)
		}
		say(out, "%s: created %s\n", name, id)
		job = &salt.Job{UUID: id}
	case spec.mismatch(job) != "" && o.check:
		say(out, "%s: WRONG, %s\n", name, spec.mismatch(job))
		return true, nil
	case spec.mismatch(job) != "":
		if _, err := spec.save(ctx, job.UUID); err != nil {
			return false, fmt.Errorf("repair %s: %w", name, err)
		}
		say(out, "%s: repaired %s, it %s\n", name, job.UUID, spec.mismatch(job))
		access = job.Metadata.Auth.Access
	default:
		say(out, "%s: ok %s\n", name, job.UUID)
		access = job.Metadata.Auth.Access
	}

	grant := maps.Clone(access[o.role])
	if grant != nil && grant["run"] && grant["read"] {
		return false, nil
	}
	if o.check {
		say(out, "%s: role %s lacks run and read access\n", name, o.role)
		return true, nil
	}
	if grant == nil {
		grant = map[string]bool{}
	}
	grant["run"], grant["read"] = true, true
	merged := maps.Clone(access)
	if merged == nil {
		merged = map[string]map[string]bool{}
	}
	merged[o.role] = grant
	if err := r.SaveJobAccess(ctx, job.UUID, merged); err != nil {
		return false, fmt.Errorf("grant %s access to %s: %w", o.role, name, err)
	}
	say(out, "%s: granted role %s run and read\n", name, o.role)
	return false, nil
}
