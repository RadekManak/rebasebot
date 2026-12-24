package main

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

const partlyPolicy = `classify:
  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}
  - {trailer: Upstream-PR, as: upstream-pr}
  - {subject: '^UPSTREAM: <drop>:', as: drop}
`

// partlyMerged are the flags about what upstream did not merge.
func partlyMerged(rep report.Report) []report.Check {
	return slices.DeleteFunc(finalCheck(rep, report.CheckForkChange), func(c report.Check) bool { return c.Kind != report.ForkChangePartlyMerged })
}

// onlyLacks reports that the sync stops at one question, about these lines
// that upstream did not merge.
func onlyLacks(rep report.Report, lines ...string) bool {
	cs := partlyMerged(rep)
	return rep.Outcome == report.VerificationFailed && rep.OpenChecks() == 1 && len(cs) == 1 && cs[0].Open() && slices.Equal(cs[0].Lines, lines)
}

// partlyFork is a fork whose carry of pull request 7 fixes lines 2, 5 and 8
// of up.txt and adds guard.txt. Upstream merges the part of it in merged.
type partlyFork struct {
	*publishFork
	carry, own, merged string
}

func newPartlyFork(t *testing.T, subject string, merged map[string]string) *partlyFork {
	t.Helper()
	r := newRepo(t)
	f := &partlyFork{publishFork: &publishFork{repairFork: &repairFork{repo: r}, remote: t.TempDir()}}
	r.commit("base", map[string]string{"up.txt": numbered(9, nil), ".rebasebot.yaml": partlyPolicy})
	r.git("branch", "upstream")
	f.carry = r.commit(subject, map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 5: "fix 5", 8: "fix 8"}), "guard.txt": lines("guard")})
	f.own = r.commit("UPSTREAM: <carry>: own", map[string]string{"own.txt": lines("own")})
	r.upstreamHas("Fix a crash (#7)", merged)
	f.merged = r.git("rev-parse", "upstream")
	r.git("init", "-q", "--bare", "-b", "main", f.remote)
	r.git("remote", "add", "origin", f.remote)
	r.git("push", "-q", "origin", "main", "upstream")
	return f
}

// asks requires that the sync stops at one question, about the carry and
// these lines.
func (f *partlyFork) asks(rep report.Report, lines ...string) report.Check {
	f.t.Helper()
	cs := partlyMerged(rep)
	if !onlyLacks(rep, lines...) || cs[0].Commit != f.carry {
		f.t.Fatalf("%s (%s) with %+v, want one question about %q", rep.Outcome, rep.Reason, cs, lines)
	}
	return cs[0]
}

// settled requires a ready sync, with the question accepted or none.
func (f *partlyFork) settled(rep report.Report, accepted bool) {
	f.t.Helper()
	cs := partlyMerged(rep)
	if rep.Outcome != report.Ready || len(cs) > 1 || accepted != (len(cs) == 1 && cs[0].Accepted != nil) {
		f.t.Fatalf("%s (%s) with %+v", rep.Outcome, rep.Reason, cs)
	}
}

// acceptEdit accepts what the checks say about a person's edit of a carry.
func (f *partlyFork) acceptEdit(carry string) report.Report {
	f.t.Helper()
	rep, _ := f.json("report")
	args := []string{"accept"}
	for _, c := range openChecks(resultFor(f.t, rep, carry).Checks) {
		args = append(args, "--flag", c.ID)
	}
	rep, code := f.json(append(args, "--reason", "keep the fix")...)
	if code != 0 && rep.Outcome != report.VerificationFailed {
		f.t.Fatalf("accept: exit %d, %s (%s)", code, rep.Outcome, rep.Reason)
	}
	return rep
}

// moves gives upstream a commit and takes the published sync onto it.
func (f *partlyFork) moves(url, msg string, files map[string]string) report.Report {
	f.t.Helper()
	f.upstreamHas(msg, files)
	f.git("push", "-q", "origin", "upstream")
	rep, _ := f.json("resume", url, "--onto", "upstream")
	return rep
}

// Three carries that syncs dropped because upstream had merged their pull
// request, each in a form that left out something the fork needed: the
// health check of openshift/cloud-provider-aws needed an option that the
// fork did not set, openshift/kubernetes-autoscaler lost the flag that its
// operator passes, and a fork of t3code lost its files of its own.
func TestPartlyMergedCarriesThatForksNeededStopTheSync(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		message               string
		base, carry, upstream map[string]string
		merge                 string
		lines                 []string
	}{
		"cloud-provider-aws 622": {
			message: "UPSTREAM: 622: Update health checks to use Kube-Proxy when no other configuration is provided",
			base: map[string]string{
				"pkg/providers/v1/aws.go": lines("package aws", "", "func (c *Cloud) EnsureLoadBalancer() error {",
					"	klog.V(4).Infof(\"service %v does not need custom health checks\", apiService.Name)",
					"	annotationProtocol := strings.ToLower(annotations[ServiceAnnotationLoadBalancerBEProtocol])",
					"	var hcProtocol string",
					"	if annotationProtocol == \"https\" || annotationProtocol == \"ssl\" {", "		hcProtocol = \"SSL\"", "	} else {", "		hcProtocol = \"TCP\"", "	}",
					"	// there must be no path on TCP health check",
					"	err = c.ensureLoadBalancerHealthCheck(loadBalancer, hcProtocol, tcpHealthCheckPort, \"\", annotations)", "	return err", "}"),
				"pkg/providers/v1/aws_loadbalancer.go": lines("package aws", "", "var (", "	defaultHealthCheckPath = \"/\"", ")"),
			},
			carry: map[string]string{
				"pkg/providers/v1/aws.go": lines("package aws", "", "func (c *Cloud) EnsureLoadBalancer() error {",
					"	klog.V(4).Infof(\"service %v does not need custom health checks\", apiService.Name)", "",
					"	// Use the kube-proxy port as the health check port for non-local services.",
					"	err = c.ensureLoadBalancerHealthCheck(loadBalancer, \"HTTP\", kubeProxyHealthCheckPortInt, kubeProxyHealthCheckPath, annotations)", "	return err", "}"),
				"pkg/providers/v1/aws_loadbalancer.go": lines("package aws", "", "var (", "	defaultHealthCheckPath = \"/\"", "",
					"	kubeProxyHealthCheckPortInt = int32(10256)", "	kubeProxyHealthCheckPath    = \"/healthz\"", ")"),
			},
			merge: "Merge pull request #622 from someone/kube-proxy-health-checks",
			upstream: map[string]string{
				"pkg/providers/v1/aws.go": lines("package aws", "", "func (c *Cloud) EnsureLoadBalancer() error {",
					"	klog.V(4).Infof(\"service %v does not need custom health checks\", apiService.Name)", "	var hcPath string", "	hcPort := tcpHealthCheckPort", "",
					"	annotationProtocol := strings.ToLower(annotations[ServiceAnnotationLoadBalancerBEProtocol])",
					"	var hcProtocol string",
					"	if annotationProtocol == \"https\" || annotationProtocol == \"ssl\" {", "		hcProtocol = \"SSL\"", "	} else {", "		hcProtocol = \"TCP\"", "	}", "",
					"	if c.cfg.Global.ClusterServiceLoadBalancerHealthProbeMode == config.ClusterServiceLoadBalancerHealthProbeModeShared {",
					"		// Use the kube-proxy port as the health check port for non-local services.", "		hcProtocol = \"HTTP\"", "		hcPath = defaultKubeProxyHealthCheckPath", "		hcPort = int32(defaultKubeProxyHealthCheckPort)", "	}", "",
					"	err = c.ensureLoadBalancerHealthCheck(loadBalancer, hcProtocol, hcPort, hcPath, annotations)", "	return err", "}"),
				"pkg/providers/v1/aws_loadbalancer.go": lines("package aws", "", "var (", "	defaultHealthCheckPath = \"/\"", "",
					"	defaultKubeProxyHealthCheckPort = 10256", "	defaultKubeProxyHealthCheckPath = \"/healthz\"", ")"),
			},
			lines: []string{
				"pkg/providers/v1/aws.go: +err = c.ensureLoadBalancerHealthCheck(loadBalancer, \"HTTP\", kubeProxyHealthCheckPortInt, kubeProxyHealthCheckPath, annotations)",
				"pkg/providers/v1/aws.go: -annotationProtocol := strings.ToLower(annotations[ServiceAnnotationLoadBalancerBEProtocol])",
				"pkg/providers/v1/aws.go: -hcProtocol = \"SSL\"", "pkg/providers/v1/aws.go: -hcProtocol = \"TCP\"",
				"pkg/providers/v1/aws.go: -if annotationProtocol == \"https\" || annotationProtocol == \"ssl\" {",
				"pkg/providers/v1/aws.go: -var hcProtocol string", "pkg/providers/v1/aws.go: -} else {",
				"pkg/providers/v1/aws_loadbalancer.go: +kubeProxyHealthCheckPath = \"/healthz\"",
				"pkg/providers/v1/aws_loadbalancer.go: +kubeProxyHealthCheckPortInt = int32(10256)",
			},
		},
		"kubernetes-autoscaler 6066": {
			message: "UPSTREAM: 6066: Allow overriding the kubernetes.io/arch label set by the scale from zero methods via a new cmdline arg",
			base: map[string]string{
				"main.go":                    lines("package main", "", "import (", "	\"fmt\"", "	\"net/http\"", ")", "", "func main() {", "	utilfeature.DefaultMutableFeatureGate.AddFlag(pflag.CommandLine)", "	kube_flag.InitFlags()", "}"),
				"clusterapi/nodegroup.go":    lines("package clusterapi", "", "func buildGenericLabels() {", "	m[corev1.LabelArchStable] = cloudprovider.DefaultArch", "	m[corev1.LabelOSStable] = cloudprovider.DefaultOS", "}"),
				"clusterapi/capi_utils.go":   lines("package clusterapi", "", "const maxPodsKey = \"maxPods\""),
				"clusterapi/README.md":       lines("# Scale from zero", "", "## Specifying a Custom Resource Group"),
				"utils/cpu/another_thing.go": lines("package cpu"),
			},
			carry: map[string]string{
				"main.go":                   lines("package main", "", "import (", "	\"fmt\"", "	\"k8s.io/autoscaler/cluster-autoscaler/utils/cpu\"", "	\"net/http\"", ")", "", "func main() {", "	utilfeature.DefaultMutableFeatureGate.AddFlag(pflag.CommandLine)", "	cpu.BindFlags(pflag.CommandLine)", "	kube_flag.InitFlags()", "}"),
				"clusterapi/nodegroup.go":   lines("package clusterapi", "", "func buildGenericLabels() {", "	m[corev1.LabelArchStable] = cpu.GetDefaultScaleFromZeroArchitecture().Name()", "	m[corev1.LabelOSStable] = cloudprovider.DefaultOS", "}"),
				"utils/cpu/architecture.go": lines("package cpu", "", "// Amd64 is used if the Architecture is x86_64", "const scaleUpFromZeroDefaultArchFlag = \"scale-up-from-zero-default-arch\"", "", "func GetDefaultScaleFromZeroArchitecture() SystemArchitecture {"),
			},
			merge: "Merge pull request #6066 from someone/fix-default-label-arch",
			upstream: map[string]string{
				"clusterapi/nodegroup.go":  lines("package clusterapi", "", "func buildGenericLabels() {", "	m[corev1.LabelArchStable] = GetDefaultScaleFromZeroArchitecture().Name()", "	m[corev1.LabelOSStable] = cloudprovider.DefaultOS", "}"),
				"clusterapi/capi_utils.go": lines("package clusterapi", "", "const maxPodsKey = \"maxPods\"", "", "// Amd64 is used if the Architecture is x86_64", "const scaleUpFromZeroDefaultEnvVar = \"CAPI_SCALE_ZERO_DEFAULT_ARCH\"", "", "func GetDefaultScaleFromZeroArchitecture() SystemArchitecture {"),
				"clusterapi/README.md":     lines("# Scale from zero", "", "should also set the `CAPI_SCALE_ZERO_DEFAULT_ARCH` environment variable", "", "## Specifying a Custom Resource Group"),
			},
			lines: []string{
				"clusterapi/nodegroup.go: +m[corev1.LabelArchStable] = cpu.GetDefaultScaleFromZeroArchitecture().Name()",
				"main.go: +\"k8s.io/autoscaler/cluster-autoscaler/utils/cpu\"", "main.go: +cpu.BindFlags(pflag.CommandLine)",
				"utils/cpu/architecture.go: +const scaleUpFromZeroDefaultArchFlag = \"scale-up-from-zero-default-arch\"",
				"utils/cpu/architecture.go: +package cpu",
			},
		},
		"t3code 25069": {
			message: "fork: filter the sidebar by environment\n\nThis adapts the environment filter to the fork's hook rules.\n\nUpstream-PR: 25069",
			base: map[string]string{
				".github/fork/surface.txt":            lines("apps/web/src/main.tsx # fork: start"),
				"apps/web/src/components/Sidebar.tsx": lines("const projectGroups = useSidebarProjectGroups();", "const threadSearch = useThreadSearch(connectedEnvironmentIds, query);", "return <SidebarContent projectGroups={projectGroups} />;"),
				"apps/web/src/i18n/en.json":           lines("{", "  \"sidebar.title\": \"Projects\"", "}"),
			},
			carry: map[string]string{
				".github/fork/surface.txt": lines("apps/web/src/main.tsx # fork: start", "apps/web/src/components/Sidebar.tsx # fork: filter the sidebar by environment"),
				"apps/web/src/components/Sidebar.tsx": lines("const allProjectGroups = useSidebarProjectGroups();", "const environmentFilter = useSidebarEnvironmentFilter(allProjectGroups);", "const { projectGroups } = environmentFilter;",
					"const threadSearch = useThreadSearch(environmentFilter.visibleEnvironmentIds(connectedEnvironmentIds), query);", "return <SidebarContent projectGroups={projectGroups} />;"),
				"apps/web/src/fork/environmentFilter/filter.ts": lines("export const HIDDEN_ENVIRONMENTS_KEY = \"fork.hiddenEnvironments\";"),
				"apps/web/src/i18n/en.json":                     lines("{", "  \"sidebar.title\": \"Projects\",", "  \"sidebar.environments\": \"Environments\"", "}"),
			},
			merge: "feat(web): filter sidebar projects and threads by environment (#25069)",
			upstream: map[string]string{
				"apps/web/src/components/Sidebar.tsx":                  lines("const projectGroups = useSidebarProjectGroups(selectedEnvironment);", "const threadSearch = useThreadSearch(searchableEnvironmentIds, query);", "return <SidebarContent projectGroups={projectGroups} />;"),
				"apps/web/src/components/SidebarEnvironmentFilter.tsx": lines("export function SidebarEnvironmentFilter() {"),
				"apps/web/src/i18n/en.json":                            lines("{", "  \"sidebar.title\": \"Projects\",", "  \"sidebar.environments\": \"Environments\"", "}"),
			},
			lines: []string{
				".github/fork/surface.txt: +apps/web/src/components/Sidebar.tsx # fork: filter the sidebar by environment",
				"apps/web/src/components/Sidebar.tsx: +const allProjectGroups = useSidebarProjectGroups();",
				"apps/web/src/components/Sidebar.tsx: +const environmentFilter = useSidebarEnvironmentFilter(allProjectGroups);",
				"apps/web/src/components/Sidebar.tsx: +const threadSearch = useThreadSearch(environmentFilter.visibleEnvironmentIds(connectedEnvironmentIds), query);",
				"apps/web/src/components/Sidebar.tsx: +const { projectGroups } = environmentFilter;",
				"apps/web/src/fork/environmentFilter/filter.ts: +export const HIDDEN_ENVIRONMENTS_KEY = \"fork.hiddenEnvironments\";",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", c.base)
			r.git("branch", "upstream")
			r.commit("policy", map[string]string{".rebasebot.yaml": partlyPolicy})
			carry := r.commit(c.message, c.carry)
			r.git("checkout", "-q", "upstream")
			if strings.HasPrefix(c.merge, "Merge ") {
				r.git("checkout", "-q", "-b", "feature")
				r.commit("the change", c.upstream)
				r.git("checkout", "-q", "upstream")
				r.mergeNoFF("feature", c.merge)
			} else {
				r.commit(c.merge, c.upstream)
			}
			r.commit("upstream: later", map[string]string{"later.txt": lines("later")})
			r.git("checkout", "-q", "main")

			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			cs := partlyMerged(rep)
			if code == 0 || rep.Outcome != report.VerificationFailed || rep.OpenChecks() != 1 || len(cs) != 1 || !cs[0].Open() || cs[0].Commit != carry || !slices.Equal(cs[0].Lines, c.lines) {
				t.Fatalf("exit %d, %s (%s) with %+v", code, rep.Outcome, rep.Reason, cs)
			}
			out := r.cli("show", carry[:10]).stdout
			for _, l := range append([]string{carry[:7], cs[0].ID}, c.lines...) {
				if !strings.Contains(out, l) {
					t.Errorf("show lacks %q:\n%s", l, out)
				}
			}
			if rep, code = r.json("accept", "--flag", cs[0].ID, "--reason", "upstream's form is enough"); code != 0 || rep.Outcome != report.Ready {
				t.Errorf("accept: exit %d, %s (%s)", code, rep.Outcome, rep.Reason)
			}
		})
	}
}

// A person lets the missing lines go once. That holds while the PR is open,
// in another clone and on a newer upstream, for the same lines or fewer of
// them, and the next sync asks nothing. When more of the carry goes missing
// it holds no longer.
func TestWhatUpstreamDidNotMergeIsAcceptedOnce(t *testing.T) {
	t.Parallel()
	const carry = "UPSTREAM: 7: fix a crash"
	only2 := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2"})}
	t.Run("the same lines or fewer", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, carry, only2)
		rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		k := f.asks(rep, "guard.txt: +guard", "up.txt: +fix 5", "up.txt: +fix 8", "up.txt: -line 5", "up.txt: -line 8")
		if body := f.pr(1).Body; !strings.Contains(body, "up.txt: +fix 5") || !strings.Contains(body, k.ID) || !strings.Contains(body, f.carry[:7]) {
			t.Errorf("the PR does not ask about it:\n%s", body)
		}
		url := rep.Publish.PR.URL
		rep, _ = f.json("accept", "--flag", k.ID, "--reason", "not needed")
		f.settled(rep, true)
		if _, code := f.json("publish"); code != 0 {
			t.Fatalf("publish: exit %d", code)
		}
		if body := f.pr(1).Body; !strings.Contains(body, "not needed") || !strings.Contains(body, "without the rest of "+f.carry[:12]+" "+carry) {
			t.Errorf("the PR does not say what was accepted:\n%s", body)
		}
		c := f.clone()
		rep, _ = c.json("resume", url)
		f.settled(rep, true)
		rep, _ = c.json("verify")
		f.settled(rep, true)

		f.settled(f.moves(url, "upstream: other", map[string]string{"other.txt": lines("other")}), true)
		f.settled(f.moves(url, "upstream: fix 8 too", map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 8: "fix 8"})}), true)
		rep = f.moves(url, "upstream: not fix 8", only2)
		f.settled(rep, true)

		f.git("merge", "-q", "--no-ff", "-m", "Merge pull request #1", rep.Head)
		past, _ := f.json("audit", "--sync", rep.SyncMerge)
		if cs := partlyMerged(past); len(cs) != 1 || !cs[0].Open() || !slices.Equal(cs[0].Lines, k.Lines) || !strings.Contains(cs[0].Evidence, "Put what the fork still needs in a commit of its own") || strings.Contains(cs[0].Evidence, "accept") {
			t.Errorf("the audit says %+v", cs)
		}
		f.upstreamHas("upstream: later", map[string]string{"later.txt": lines("later")})
		rep, _ = f.json("sync", "--onto", "upstream", "--no-publish")
		f.settled(rep, false)
	})
	t.Run("more lines", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, carry, only2)
		f.upstreamHas("upstream: fix 8 too", map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 8: "fix 8"})})
		f.git("push", "-q", "origin", "upstream")
		rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		k := f.asks(rep, "guard.txt: +guard", "up.txt: +fix 5", "up.txt: -line 5")
		url := rep.Publish.PR.URL
		rep, _ = f.json("accept", "--flag", k.ID, "--reason", "not needed")
		f.settled(rep, true)
		f.json("publish")
		rep = f.moves(url, "upstream: not fix 8", only2)
		f.asks(rep, "guard.txt: +guard", "up.txt: +fix 5", "up.txt: +fix 8", "up.txt: -line 5", "up.txt: -line 8")
		if d := rep.Decisions[len(rep.Decisions)-1]; d.Status != report.DecisionStale || !strings.Contains(d.Note, "up.txt: +fix 8, up.txt: -line 8, which this acceptance did not see") {
			t.Errorf("the decision is %+v", d)
		}
	})
}

// The question names the commands that keep what upstream did not merge,
// and they do.
func TestWhatUpstreamDidNotMergeCanBeKept(t *testing.T) {
	t.Parallel()
	only2 := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2"})}
	whole := numbered(9, map[int]string{2: "fix 2", 5: "fix 5", 8: "fix 8"})
	missing := []string{"guard.txt: +guard", "up.txt: +fix 5", "up.txt: +fix 8", "up.txt: -line 5", "up.txt: -line 8"}
	// next lands the sync and requires that the one after it is ready and
	// keeps the fix.
	next := func(f *partlyFork, rep report.Report) {
		f.t.Helper()
		f.git("merge", "-q", "--no-ff", "-m", "Merge pull request #1", rep.Head)
		f.upstreamHas("upstream: later", map[string]string{"later.txt": lines("later")})
		rep, _ = f.json("sync", "--onto", "upstream", "--no-publish")
		f.settled(rep, false)
		if got := f.blob(rep.Head, "up.txt"); got != whole {
			f.t.Errorf("up.txt after the next sync is\n%s", got)
		}
	}
	t.Run("in a carry that stays", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", only2)
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		k := f.asks(rep, missing...)
		cmd := regexp.MustCompile(`rebasebot edit (\w+) --fold-in (\w+),`).FindStringSubmatch(k.Evidence)
		if cmd == nil || !strings.HasPrefix(f.own, cmd[1]) || !strings.HasPrefix(f.carry, cmd[2]) {
			t.Fatalf("no command to keep it in %s: %s", f.own[:7], k.Evidence)
		}
		opened, code := f.json("edit", cmd[1], "--fold-in", cmd[2])
		if code != 0 || opened.Repair == nil {
			t.Fatalf("edit: exit %d (%s)", code, opened.Reason)
		}
		if got := f.read(filepath.Join(opened.Repair.Worktree, "up.txt")); got != whole {
			t.Errorf("the worktree has up.txt\n%s", got)
		}
		f.json("continue")
		rep = f.acceptEdit(f.own)
		f.settled(rep, false)
		if got := f.blob(rep.Head, "guard.txt"); got != lines("guard") {
			t.Errorf("guard.txt is %q", got)
		}
		next(f, rep)
	})
	t.Run("part of it in a carry that stays", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", only2)
		f.json("sync", "--onto", "upstream", "--no-publish")
		opened, _ := f.json("edit", f.own[:7])
		f.write(filepath.Join(opened.Repair.Worktree, "guard.txt"), lines("guard"))
		f.git("-C", opened.Repair.Worktree, "add", "guard.txt")
		f.json("continue")
		f.asks(f.acceptEdit(f.own), missing[1:]...)
	})
	t.Run("as the whole carry", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: don't [crash] on a.b (again)", only2)
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		k := f.asks(rep, missing...)
		entry := regexp.MustCompile(`commit (- \{.*\}) as the first classify entry`).FindStringSubmatch(k.Evidence)
		if entry == nil {
			t.Fatalf("no entry to keep it: %s", k.Evidence)
		}
		f.commit("policy: keep the fix", map[string]string{".rebasebot.yaml": strings.Replace(partlyPolicy, "classify:\n", "classify:\n  "+entry[1]+"\n", 1)})
		rep, _ = f.json("sync", "--onto", "upstream", "--no-publish")
		f.settled(rep, false)
		if res := resultFor(t, rep, f.carry); res.Outcome == report.Dropped {
			t.Fatalf("the carry is %s: %s", res.Outcome, res.Evidence)
		}
		next(f, rep)
	})
}

// Nobody is asked about a carry that a person or the policy drops as such,
// nor about one whose change is all there. A sync by merge drops no carry.
func TestNoQuestionAboutOtherDroppedCarries(t *testing.T) {
	t.Parallel()
	only2 := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2"})}
	quiet := func(f *partlyFork, rep report.Report) {
		f.t.Helper()
		f.settled(rep, false)
		if len(partlyMerged(rep)) > 0 {
			f.t.Errorf("a question about %+v", partlyMerged(rep))
		}
	}
	t.Run("a person excludes it", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", only2)
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish", "--exclude-commits", f.carry, "--reason", "not needed")
		quiet(f, rep)
	})
	t.Run("a person drops it", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: <carry>: fix a crash", only2)
		f.json("sync", "--onto", "upstream", "--no-publish")
		rep, _ := f.json("drop", f.carry, "--reason", "not needed")
		quiet(f, rep)
	})
	t.Run("the policy drops it", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: <drop>: fix a crash", only2)
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		quiet(f, rep)
	})
	t.Run("upstream merged all of it", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", map[string]string{"up.txt": numbered(9, map[int]string{1: "new 1", 2: "fix 2", 5: "fix 5", 8: "fix 8"}), "guard.txt": lines("guard")})
		f.upstreamHas("upstream: work on it", map[string]string{"up.txt": numbered(9, map[int]string{5: "fixed better", 8: "fix 8"})})
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		quiet(f, rep)
	})
	t.Run("a sync by merge", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", only2)
		f.commit("policy: merge", map[string]string{".rebasebot.yaml": "strategy: merge\n"})
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		quiet(f, rep)
		if got := f.blob(rep.Head, "up.txt"); got != numbered(9, map[int]string{2: "fix 2", 5: "fix 5", 8: "fix 8"}) {
			t.Errorf("up.txt is\n%s", got)
		}
	})
	t.Run("a drop of it leads to the question", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", only2)
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		k := partlyMerged(rep)[0]
		rep, _ = f.json("drop", f.carry, "--reason", "not needed")
		if len(rep.NextActions) == 0 || rep.NextActions[0].Command != "rebasebot accept --flag "+k.ID+" --dry-run" {
			t.Errorf("drop leads to %+v", rep.NextActions)
		}
	})
}

// Somebody can propose the same branch to the fork and to upstream. Upstream
// then merges the fork's own commit, so no carry has it, and what that merge
// left out goes with the sync. A person is asked once, as about a carry that
// upstream merged in part.
func TestCommitThatUpstreamMergedItself(t *testing.T) {
	t.Parallel()
	const guard = "guard.txt: +guard"
	fix := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 8: "fix 8"}), "guard.txt": lines("guard")}
	// upstream merges the fork's fix, with these files in the merge.
	fork := func(t *testing.T, policy string, merged map[string]string) (r *repo, sha string) {
		r = newRepo(t)
		r.commit("base", map[string]string{"up.txt": numbered(9, nil), ".rebasebot.yaml": policy})
		r.git("branch", "upstream")
		sha = r.commit("UPSTREAM: 7: fix a crash", fix)
		r.git("branch", "fix")
		r.commit("own", map[string]string{"own.txt": lines("own")})
		r.git("checkout", "-q", "upstream")
		r.commit("upstream: other", map[string]string{"other.txt": lines("other")})
		r.git("merge", "-q", "--no-ff", "--no-commit", "fix")
		for path, text := range merged {
			if text == "" {
				r.git("rm", "-q", "-f", path)
			} else {
				r.write(path, text)
				r.git("add", path)
			}
		}
		r.git("commit", "-q", "-m", "Merge pull request #7 from someone/fix")
		r.commit("upstream: later", map[string]string{"later.txt": lines("later")})
		r.git("checkout", "-q", "main")
		return r, sha
	}
	// asked requires that the sync stops at one question, about the commit.
	asked := func(t *testing.T, r *repo, sha, kind, words string) report.Check {
		t.Helper()
		rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
		cs := finalCheck(rep, report.CheckForkChange)
		if rep.Outcome != report.VerificationFailed || rep.OpenChecks() != 1 || len(cs) != 1 || !cs[0].Open() || cs[0].Kind != kind || !strings.Contains(cs[0].Evidence, sha[:12]) && cs[0].Commit != sha || !strings.Contains(cs[0].Evidence, words) {
			t.Fatalf("%s (%s) with %+v, want one question", rep.Outcome, rep.Reason, cs)
		}
		return cs[0]
	}
	// once accepts the question, lands the sync and requires that the next
	// sync is ready without it.
	once := func(t *testing.T, r *repo, id string) {
		t.Helper()
		rep, code := r.json("accept", "--flag", id, "--reason", "not needed")
		if code != 0 || rep.Outcome != report.Ready {
			t.Fatalf("accept: exit %d, %s (%s)", code, rep.Outcome, rep.Reason)
		}
		r.git("merge", "-q", "--ff-only", rep.Head)
		r.upstreamHas("upstream: more", map[string]string{"more.txt": lines("more")})
		rep, _ = r.json("sync", "--onto", "upstream", "--no-publish")
		if cs := finalCheck(rep, report.CheckForkChange); rep.Outcome != report.Ready || len(cs) > 0 {
			t.Errorf("the next sync is %s (%s) with %+v", rep.Outcome, rep.Reason, cs)
		}
	}
	for strategy, policy := range map[string]string{"replay": partlyPolicy, "merge": "strategy: merge\n"} {
		t.Run(strategy+", left out in the merge", func(t *testing.T) {
			t.Parallel()
			r, sha := fork(t, policy, map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2"}), "guard.txt": ""})
			k := asked(t, r, sha, report.ForkChangeMergedItself, "cherry-pick the commit onto the destination once this sync has landed, under a subject that names no pull request")
			if want := []string{guard, "up.txt: +fix 8", "up.txt: -line 8"}; !slices.Equal(k.Lines, want) {
				t.Errorf("the question is about %q, want %q", k.Lines, want)
			}
			once(t, r, k.ID)
		})
		t.Run(strategy+", reverted", func(t *testing.T) {
			t.Parallel()
			r, sha := fork(t, policy, nil)
			r.upstreamHas("Go back to the old way", map[string]string{"up.txt": numbered(9, nil), "guard.txt": ""})
			once(t, r, asked(t, r, sha, report.ForkChangeTakenBack, "upstream has taken the change back since").ID)
		})
		t.Run(strategy+", all there", func(t *testing.T) {
			t.Parallel()
			r, _ := fork(t, policy, nil)
			r.upstreamHas("Fix it better", map[string]string{"up.txt": numbered(9, map[int]string{2: "fixed better", 8: "fix 8"})})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			if cs := finalCheck(rep, report.CheckForkChange); rep.Outcome != report.Ready || len(cs) > 0 {
				t.Errorf("%s (%s) with %+v", rep.Outcome, rep.Reason, cs)
			}
		})
	}
	t.Run("kept", func(t *testing.T) {
		t.Parallel()
		r, sha := fork(t, partlyPolicy, map[string]string{"guard.txt": ""})
		k := asked(t, r, sha, report.ForkChangeMergedItself, "")
		rep, _ := r.json("accept", "--flag", k.ID, "--reason", "it comes back in a commit of its own")
		r.git("merge", "-q", "--ff-only", rep.Head)
		r.git("cherry-pick", "--no-commit", sha)
		r.git("commit", "-q", "-m", "fix a crash")
		r.upstreamHas("upstream: more", map[string]string{"more.txt": lines("more")})
		rep, _ = r.json("sync", "--onto", "upstream", "--no-publish")
		if rep.Outcome != report.Ready || r.blob(rep.Head, "guard.txt") != lines("guard") {
			t.Errorf("the next sync is %s (%s) with %+v", rep.Outcome, rep.Reason, finalCheck(rep, report.CheckForkChange))
		}
	})
}

// takenFork is a fork whose fix upstream has merged itself. A sync has landed
// with it, so the fork has it from both sides.
type takenFork struct {
	*publishFork
	fix string
}

// newTakenFork lands as many syncs after upstream merged the fix.
func newTakenFork(t *testing.T, policy string, syncs int) *takenFork {
	t.Helper()
	return newTakenForkOf(t, "UPSTREAM: 7: fix a crash", policy, syncs)
}

func newTakenForkOf(t *testing.T, subject, policy string, syncs int) *takenFork {
	t.Helper()
	r := newRepo(t)
	f := &takenFork{publishFork: &publishFork{repairFork: &repairFork{repo: r}, remote: t.TempDir()}}
	r.commit("base", map[string]string{"up.txt": numbered(9, nil), ".rebasebot.yaml": policy})
	r.git("branch", "upstream")
	f.fix = r.commit(subject, map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 8: "fix 8"}), "guard.txt": lines("guard")})
	r.git("branch", "fix")
	r.commit("own", map[string]string{"own.txt": lines("own")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: other", map[string]string{"other.txt": lines("other")})
	r.git("merge", "-q", "--no-ff", "-m", "Merge pull request #7 from someone/fix", "fix")
	r.git("checkout", "-q", "main")
	for n := range syncs {
		f.lands(f.syncs("upstream: later", map[string]string{"later.txt": numbered(n+1, nil)}))
	}
	return f
}

// syncs gives upstream a commit and syncs with it.
func (f *takenFork) syncs(msg string, files map[string]string) report.Report {
	f.t.Helper()
	f.upstreamHas(msg, files)
	rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	return rep
}

// lands requires that rep is ready, with no question about the fix unless it
// is accepted, and makes it the destination.
func (f *takenFork) lands(rep report.Report) {
	f.t.Helper()
	if cs := finalCheck(rep, report.CheckForkChange); rep.Outcome != report.Ready || slices.ContainsFunc(cs, func(c report.Check) bool { return c.Accepted == nil }) {
		f.t.Fatalf("%s (%s) with %+v", rep.Outcome, rep.Reason, cs)
	}
	f.git("merge", "-q", "--ff-only", rep.Head)
}

// asks requires that the sync stops at one question, which names the fix,
// the tip of upstream as what took it back, and these lines.
func (f *takenFork) asks(rep report.Report, lines ...string) report.Check {
	f.t.Helper()
	back := f.git("log", "-1", "--format=%H %s", "upstream")
	cs := finalCheck(rep, report.CheckForkChange)
	if rep.Outcome != report.VerificationFailed || rep.OpenChecks() != 1 || len(cs) != 1 || cs[0].Commit != f.fix || !slices.Equal(cs[0].Lines, lines) ||
		!strings.Contains(cs[0].Evidence, f.fix[:12]+" UPSTREAM: 7: fix a crash leaves the fork") || !strings.Contains(cs[0].Evidence, "in "+back[:12]+back[40:]+".") {
		f.t.Fatalf("%s (%s) with files %q and %+v, want one question about %q of %s, which %s takes back", rep.Outcome, rep.Reason, f.git("ls-tree", "--name-only", rep.Head), cs, lines, f.fix[:12], back)
	}
	return cs[0]
}

// Upstream can take such a commit back after a sync has landed with it. The
// fork then has it from both sides, and Git and the plan see only that
// upstream removes something of its own.
func TestCommitThatUpstreamMergedItselfAndRevertsLater(t *testing.T) {
	t.Parallel()
	fixed := func(more map[int]string) string {
		all := map[int]string{2: "fix 2", 8: "fix 8"}
		maps.Copy(all, more)
		return numbered(9, all)
	}
	was := map[string]string{"up.txt": numbered(9, nil), "guard.txt": ""}
	all := []string{"guard.txt: +guard", "up.txt: +fix 2", "up.txt: +fix 8", "up.txt: -line 2", "up.txt: -line 8"}
	for strategy, policy := range map[string]string{"replay": partlyPolicy, "merge": "strategy: merge\n"} {
		run := func(name string, do func(t *testing.T)) {
			t.Run(strategy+", "+name, func(t *testing.T) {
				t.Parallel()
				do(t)
			})
		}
		run("asked once", func(t *testing.T) {
			f := newTakenFork(t, policy, 1)
			k := f.asks(f.syncs("Go back to the old way", was), all...)
			rep, _ := f.json("accept", "--flag", k.ID, "--reason", "not needed")
			f.lands(rep)
			f.lands(f.syncs("upstream: more", map[string]string{"more.txt": lines("more")}))
		})
		run("two syncs later", func(t *testing.T) {
			f := newTakenFork(t, policy, 2)
			f.asks(f.syncs("Go back to the old way", was), all...)
		})
		run("only a part, beside a rework", func(t *testing.T) {
			f := newTakenFork(t, policy, 1)
			f.upstreamHas("Fix it better", map[string]string{"up.txt": fixed(map[int]string{2: "fixed better"})})
			f.asks(f.syncs("No guard", map[string]string{"guard.txt": ""}), "guard.txt: +guard")
		})
		run("with what upstream made of it", func(t *testing.T) {
			f := newTakenFork(t, policy, 0)
			f.lands(f.syncs("Fix it better", map[string]string{"up.txt": fixed(map[int]string{3: "and 3"})}))
			f.asks(f.syncs("Go back to the old way", was), all...)
		})
		run("kept", func(t *testing.T) {
			f := newTakenFork(t, policy, 1)
			f.upstreamHas("upstream: beside it", map[string]string{"beside.txt": lines("beside")})
			k := f.asks(f.syncs("Go back to the old way", was), all...)
			if want := "To keep it, accept it as well, and cherry-pick the commit onto the destination once this sync has landed, under a subject that names no pull request"; !strings.Contains(k.Evidence, want) {
				t.Errorf("it does not say how to keep it: %s", k.Evidence)
			}
			rep, _ := f.json("accept", "--flag", k.ID, "--reason", "it comes back in a commit of its own")
			f.lands(rep)
			f.git("cherry-pick", "--no-commit", f.fix)
			f.git("commit", "-q", "-m", "fix a crash")
			rep = f.syncs("upstream: more", map[string]string{"more.txt": lines("more")})
			f.lands(rep)
			if got := f.blob(rep.Head, "guard.txt"); got != lines("guard") || f.blob(rep.Head, "up.txt") != fixed(nil) {
				t.Errorf("the next sync has guard.txt %q", got)
			}
		})
		// The fork has all of this from upstream, or has given it up itself.
		run("nothing of the fork's", func(t *testing.T) {
			f := newTakenFork(t, policy, 0)
			f.lands(f.syncs("Do more", map[string]string{"up.txt": fixed(map[int]string{5: "more 5"}), "more.txt": lines("more")}))
			f.git("checkout", "-q", "-b", "topic", "upstream")
			f.commit("side", map[string]string{"side.txt": lines("side")})
			f.git("checkout", "-q", "upstream")
			f.git("merge", "-q", "--no-ff", "-m", "Merge pull request #8 from other/topic", "topic")
			f.git("checkout", "-q", "main")
			f.lands(f.syncs("upstream: later", map[string]string{"later.txt": lines("later")}))
			f.lands(f.syncs("Do less", map[string]string{"up.txt": fixed(nil), "more.txt": "", "side.txt": ""}))
			f.commit("no guard here", map[string]string{"guard.txt": ""})
			f.lands(f.syncs("No guard", map[string]string{"guard.txt": ""}))
			f.lands(f.syncs("Fix it better", map[string]string{"up.txt": fixed(map[int]string{2: "fixed better", 8: "fixed well"})}))
		})
	}
	for name, line := range map[string]int{"beside it": 3, "over it": 2} {
		for _, subject := range []string{"UPSTREAM: 7: fix a crash", "Fix a crash"} {
			t.Run("on a line of upstream's that wrote "+name+"/"+subject, func(t *testing.T) {
				t.Parallel()
				f := newTakenForkOf(t, subject, partlyPolicy, 1)
				f.git("branch", "-f", "upstream", "upstream~1^1")
				rep := f.syncs("upstream: "+name, map[string]string{"up.txt": numbered(9, map[int]string{line: "other"})})
				want := slices.DeleteFunc(slices.Clone(all), func(l string) bool { return line == 2 && l == "up.txt: -line 2" })
				cs := slices.DeleteFunc(finalCheck(rep, report.CheckForkChange), func(c report.Check) bool { return !c.Open() })
				if rep.Outcome != report.VerificationFailed || len(cs) != 1 || cs[0].Commit != f.fix || !slices.Equal(cs[0].Lines, want) || !strings.Contains(cs[0].Evidence, "the new upstream "+f.git("rev-parse", "upstream")[:12]+" does not have it") {
					t.Errorf("%s (%s) with %+v", rep.Outcome, rep.Reason, finalCheck(rep, report.CheckForkChange))
				}
			})
		}
	}
	// What upstream takes out of the same file next is a loss that the
	// acceptance did not see.
	t.Run("more of the same file on a newer upstream", func(t *testing.T) {
		t.Parallel()
		f := newTakenFork(t, partlyPolicy, 1)
		f.git("init", "-q", "--bare", "-b", "main", f.remote)
		f.git("remote", "add", "origin", f.remote)
		f.upstreamHas("No fix 2", map[string]string{"up.txt": fixed(map[int]string{2: "line 2"})})
		f.git("push", "-q", "origin", "main", "upstream")
		rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		k := f.asks(rep, "up.txt: +fix 2", "up.txt: -line 2")
		url := rep.Publish.PR.URL
		f.json("accept", "--flag", k.ID, "--reason", "not needed")
		f.json("publish")
		f.upstreamHas("No fix 8", map[string]string{"up.txt": numbered(9, nil)})
		f.git("push", "-q", "origin", "upstream")
		rep, _ = f.json("resume", url, "--onto", "upstream")
		if cs := finalCheck(rep, report.CheckForkChange); rep.Outcome != report.VerificationFailed || len(cs) != 1 || !cs[0].Open() || !slices.Equal(cs[0].Lines, all[1:]) {
			t.Errorf("%s (%s) with %+v", rep.Outcome, rep.Reason, cs)
		}
	})
	// The acceptance is about the commit and the lines that go.
	t.Run("on a newer upstream", func(t *testing.T) {
		t.Parallel()
		f := newTakenFork(t, partlyPolicy, 1)
		f.git("init", "-q", "--bare", "-b", "main", f.remote)
		f.git("remote", "add", "origin", f.remote)
		f.upstreamHas("No guard", map[string]string{"guard.txt": ""})
		f.git("push", "-q", "origin", "main", "upstream")
		rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		k := f.asks(rep, "guard.txt: +guard")
		url := rep.Publish.PR.URL
		if body := f.pr(1).Body; !strings.Contains(body, k.ID) || !strings.Contains(body, "guard.txt: +guard") {
			t.Errorf("the PR does not ask about it:\n%s", body)
		}
		f.json("accept", "--flag", k.ID, "--reason", "not needed")
		f.json("publish")
		moves := func(msg string, files map[string]string) report.Report {
			f.upstreamHas(msg, files)
			f.git("push", "-q", "origin", "upstream")
			rep, _ := f.json("resume", url, "--onto", "upstream")
			return rep
		}
		rep = moves("upstream: more", map[string]string{"more.txt": lines("more"), "up.txt": fixed(map[int]string{5: "more 5"})})
		if cs := finalCheck(rep, report.CheckForkChange); rep.Outcome != report.Ready || len(cs) != 1 || cs[0].ID != k.ID || cs[0].Accepted == nil {
			t.Fatalf("%s (%s) with %+v", rep.Outcome, rep.Reason, cs)
		}
		rep = moves("No fix either", map[string]string{"up.txt": numbered(9, map[int]string{5: "more 5"})})
		if cs := finalCheck(rep, report.CheckForkChange); rep.Outcome != report.VerificationFailed || len(cs) != 1 || !cs[0].Open() || cs[0].ID == k.ID || !slices.Equal(cs[0].Lines, all) || !strings.Contains(cs[0].Evidence, " No fix either and ") || !strings.Contains(cs[0].Evidence, " No guard.") {
			t.Errorf("%s (%s) with %+v", rep.Outcome, rep.Reason, cs)
		}
	})
}

// Once a part of a merged change is gone or reworked, no comparison of the
// whole change shows what upstream takes out of the rest. An answer about the
// one part is none about another.
func TestRestOfAMergedChangeIsTakenOut(t *testing.T) {
	t.Parallel()
	fixed := func(more map[int]string) string {
		all := map[int]string{2: "fix 2", 5: "fix 5", 8: "fix 8"}
		maps.Copy(all, more)
		return numbered(9, all)
	}
	no5 := fixed(map[int]string{5: "line 5"})
	was := map[string]string{"up.txt": numbered(9, nil), "guard.txt": ""}
	all := map[string]string{"up.txt": fixed(nil), "guard.txt": lines("guard")}
	part := map[string]string{"up.txt": no5, "guard.txt": lines("guard")}
	rest := []string{"guard.txt: +guard", "up.txt: +fix 2", "up.txt: +fix 8", "up.txt: -line 2", "up.txt: -line 8"}
	other := map[string]string{"other.txt": lines("other")}
	step := func(f *partlyFork, msg string, files map[string]string) report.Report {
		f.t.Helper()
		f.upstreamHas(msg, files)
		rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
		return rep
	}
	// land accepts what the sync asks and makes it the destination.
	land := func(f *partlyFork, rep report.Report, asked int) {
		f.t.Helper()
		open := openChecks(rep.FinalChecks)
		for _, c := range open {
			rep, _ = f.json("accept", "--flag", c.ID, "--reason", "not needed")
		}
		if rep.Outcome != report.Ready || len(open) != asked {
			f.t.Fatalf("%s (%s) with %d questions, want %d: %+v", rep.Outcome, rep.Reason, len(open), asked, rep.FinalChecks)
		}
		f.git("merge", "-q", "--ff-only", rep.Head)
	}
	// asks requires one open question about these lines, which the tip of
	// upstream took out.
	asks := func(f *partlyFork, rep report.Report, lines ...string) report.Check {
		f.t.Helper()
		back := f.git("log", "-1", "--format=%H %s", "upstream")
		var found []report.Check
		for _, c := range openChecks(rep.FinalChecks) {
			if c.Kind == report.ForkChangePartTakenBack {
				found = append(found, c)
			}
		}
		if rep.Outcome != report.VerificationFailed || len(found) != 1 || found[0].Commit != f.carry || !slices.Equal(found[0].Lines, lines) || !strings.Contains(found[0].Evidence, " "+back[:12]+back[40:]+". ") {
			f.t.Fatalf("%s (%s) with %+v, want one question about %q, which %s takes out", rep.Outcome, rep.Reason, rep.FinalChecks, lines, back)
		}
		return found[0]
	}
	// notes requires a note about these lines, and no question.
	notes := func(f *partlyFork, rep report.Report, lines ...string) {
		f.t.Helper()
		cs := finalCheck(rep, report.CheckForkChange)
		if rep.Outcome != report.Ready || len(cs) != 1 || cs[0].Result != report.Note || cs[0].Commit != f.carry || !slices.Equal(cs[0].Lines, lines) {
			f.t.Errorf("%s (%s) with %+v, want one note about %q", rep.Outcome, rep.Reason, cs, lines)
		}
	}
	for _, c := range []struct {
		name   string
		merged map[string]string
		// The fork that merges keeps its own copy until a sync has landed.
		merges bool
		do     func(f *partlyFork, asked int)
	}{
		{"in the first sync", part, false, func(f *partlyFork, _ int) {
			rep := step(f, "Go back to the old way", was)
			asks(f, rep, rest...)
			if cs := partlyMerged(rep); len(cs) != 1 || !cs[0].Open() || !slices.Equal(cs[0].Lines, []string{"up.txt: +fix 5", "up.txt: -line 5"}) {
				f.t.Errorf("it does not ask about what upstream did not merge: %+v", cs)
			}
		}},
		{"in the first sync, of a change that upstream had merged whole", all, false, func(f *partlyFork, _ int) {
			rep := step(f, "Work on it", map[string]string{"up.txt": numbered(9, map[int]string{5: "fixed better", 8: "fix 8"}), "guard.txt": ""})
			asks(f, rep, "guard.txt: +guard", "up.txt: +fix 2", "up.txt: -line 2")
			if cs := partlyMerged(rep); len(cs) > 0 {
				f.t.Errorf("it asks about what upstream did not merge: %+v", cs)
			}
		}},
		{"after a sync landed without a part", part, true, func(f *partlyFork, asked int) {
			land(f, step(f, "upstream: other", other), asked)
			land(f, step(f, "Go back to the old way", was), 1)
			land(f, step(f, "upstream: more", map[string]string{"more.txt": lines("more")}), 0)
		}},
		{"after a part that was taken back", all, true, func(f *partlyFork, _ int) {
			land(f, step(f, "upstream: other", other), 0)
			land(f, step(f, "No fix 5", map[string]string{"up.txt": no5}), 1)
			rep := step(f, "No fix 8", map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2"})})
			asks(f, rep, "up.txt: +fix 8", "up.txt: -line 8")
			land(f, rep, 1)
			asks(f, step(f, "Go back to the old way", was), "guard.txt: +guard", "up.txt: +fix 2", "up.txt: -line 2")
		}},
		{"beside a rework", all, true, func(f *partlyFork, _ int) {
			land(f, step(f, "upstream: other", other), 0)
			f.upstreamHas("Fix it better", map[string]string{"up.txt": fixed(map[int]string{5: "fixed better"})})
			asks(f, step(f, "No guard", map[string]string{"guard.txt": ""}), "guard.txt: +guard")
		}},
		{"beside a rework in the same file", all, true, func(f *partlyFork, _ int) {
			land(f, step(f, "upstream: other", other), 0)
			f.upstreamHas("Fix it better", map[string]string{"up.txt": fixed(map[int]string{5: "fixed better"})})
			notes(f, step(f, "No fix 8", map[string]string{"up.txt": fixed(map[int]string{5: "fixed better", 8: "line 8"})}), "up.txt: +fix 8", "up.txt: -line 8")
		}},
		{"nothing but reworks", all, true, func(f *partlyFork, _ int) {
			land(f, step(f, "upstream: other", other), 0)
			land(f, step(f, "Fix it better", map[string]string{"up.txt": fixed(map[int]string{2: "better 2", 5: "better 5", 8: "better 8"}), "guard.txt": lines("better guard")}), 0)
			land(f, step(f, "No fix after all", map[string]string{"up.txt": numbered(9, map[int]string{2: "none 2", 5: "none 5", 8: "none 8"})}), 0)
		}},
		{"of which the fork has given up the rest", all, true, func(f *partlyFork, _ int) {
			land(f, step(f, "upstream: other", other), 0)
			f.commit("not here", map[string]string{"guard.txt": "", "up.txt": fixed(map[int]string{8: "line 8"})})
			f.upstreamHas("Fix it better", map[string]string{"up.txt": fixed(map[int]string{5: "fixed better"})})
			land(f, step(f, "Less", map[string]string{"guard.txt": "", "up.txt": fixed(map[int]string{5: "fixed better", 8: "line 8"})}), 0)
		}},
	} {
		for _, strategy := range []string{"replay", "merge"} {
			if strategy == "merge" && !c.merges {
				continue
			}
			t.Run(c.name+"/"+strategy, func(t *testing.T) {
				t.Parallel()
				f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", maps.Clone(c.merged))
				asked := 1
				if strategy == "merge" {
					f.commit("policy", map[string]string{".rebasebot.yaml": "strategy: merge\n"})
					asked = 0
				}
				c.do(f, asked)
			})
		}
	}
	t.Run("while the sync is open", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", maps.Clone(part))
		rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		k := f.asks(rep, "up.txt: +fix 5", "up.txt: -line 5")
		url := rep.Publish.PR.URL
		f.json("accept", "--flag", k.ID, "--reason", "not needed")
		f.json("publish")
		rep = f.moves(url, "No guard", map[string]string{"guard.txt": ""})
		guard := asks(f, rep, "guard.txt: +guard")
		if cs := partlyMerged(rep); len(cs) != 1 || cs[0].ID != k.ID || cs[0].Accepted == nil {
			t.Errorf("the first answer does not hold: %+v", cs)
		}
		f.json("accept", "--flag", guard.ID, "--reason", "not needed")
		f.json("publish")
		// That is no answer about what goes next.
		again := asks(f, f.moves(url, "Go back to the old way", was), rest...)
		if again.ID == guard.ID {
			t.Errorf("the question about more lines is still %s", guard.ID)
		}
		f.json("accept", "--flag", again.ID, "--reason", "not needed")
		f.json("publish")
		// Upstream takes some of it in again.
		if rep = f.moves(url, "Guard it again", map[string]string{"guard.txt": lines("guard")}); rep.Outcome != report.Ready {
			t.Errorf("%s (%s) with %+v, want the answer to cover fewer lines", rep.Outcome, rep.Reason, rep.FinalChecks)
		}
	})
	// What goes stands next to what stays.
	t.Run("one of two lines after each other", func(t *testing.T) {
		t.Parallel()
		both := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 3: "fix 3"}), "guard.txt": lines("guard", "and more", "and some")}
		r := newRepo(t)
		f := &partlyFork{publishFork: &publishFork{repairFork: &repairFork{repo: r}}}
		r.commit("base", map[string]string{"up.txt": numbered(9, nil), ".rebasebot.yaml": partlyPolicy})
		r.git("branch", "upstream")
		f.carry = r.commit("UPSTREAM: 7: fix a crash", maps.Clone(both))
		r.upstreamHas("Fix a crash (#7)", both)
		land(f, step(f, "upstream: other", other), 0)
		notes(f, step(f, "Less of it", map[string]string{"up.txt": numbered(9, map[int]string{3: "fix 3"}), "guard.txt": lines("guard", "and some")}),
			"guard.txt: +and more", "up.txt: +fix 2", "up.txt: -line 2")
	})
	// The answer about what the review had reworded is none about the rest.
	t.Run("of a change that a review reworded", func(t *testing.T) {
		t.Parallel()
		f := newPartlyFork(t, "UPSTREAM: 7: fix a crash", map[string]string{"up.txt": fixed(map[int]string{5: "fixed better"}), "guard.txt": lines("guard")})
		rep := step(f, "Less of it", map[string]string{"up.txt": numbered(9, map[int]string{2: "fix 2", 5: "fixed better"})})
		asks(f, rep, "up.txt: +fix 8", "up.txt: -line 8")
		if cs := partlyMerged(rep); len(cs) != 1 || !slices.Equal(cs[0].Lines, []string{"up.txt: +fix 5"}) {
			t.Errorf("it does not ask about what upstream merged in other words: %+v", cs)
		}
	})
	// Upstream merged the fork's commit under its own SHA.
	t.Run("of a commit that upstream merged itself", func(t *testing.T) {
		t.Parallel()
		f := newTakenFork(t, partlyPolicy, 1)
		no2 := map[int]string{8: "fix 8"}
		k := f.asks(f.syncs("No fix 2", map[string]string{"up.txt": numbered(9, no2)}), "up.txt: +fix 2", "up.txt: -line 2")
		rep, _ := f.json("accept", "--flag", k.ID, "--reason", "not needed")
		f.lands(rep)
		back := f.syncs("Go back to the old way", was)
		if cs := finalCheck(back, report.CheckForkChange); back.Outcome != report.VerificationFailed || len(cs) != 1 || !cs[0].Open() || cs[0].Kind != report.ForkChangeTakenBack || !slices.Equal(cs[0].Lines, []string{"guard.txt: +guard", "up.txt: +fix 8", "up.txt: -line 8"}) {
			t.Errorf("%s (%s) with %+v", back.Outcome, back.Reason, cs)
		}
	})
	// Nothing of these is gone.
	block := func(line int, last string) string {
		return "line " + strconv.Itoa(line) + "\none\ntwo\nthree\nfour\n" + last
	}
	for _, c := range []struct {
		name       string
		made, then map[int]string
	}{
		// Git puts it in again beside upstream's version of it.
		{"moved within its file", map[int]string{3: block(3, "five")}, map[int]string{17: block(17, "and five")}},
		{"one of two equal lines", map[int]string{3: "line 3\nreturn err", 17: "line 17\nreturn err"}, map[int]string{3: "line 3\nreturn err"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			f := &partlyFork{publishFork: &publishFork{repairFork: &repairFork{repo: r}}}
			r.commit("base", map[string]string{"up.txt": numbered(20, nil), ".rebasebot.yaml": partlyPolicy})
			r.git("branch", "upstream")
			all := map[int]string{10: "fix 10"}
			maps.Copy(all, c.made)
			f.carry = r.commit("UPSTREAM: 7: fix a crash", map[string]string{"up.txt": numbered(20, all)})
			r.upstreamHas("Fix a crash (#7)", map[string]string{"up.txt": numbered(20, c.made)})
			land(f, step(f, "upstream: other", other), 1)
			land(f, step(f, "Work on it", map[string]string{"up.txt": numbered(20, c.then)}), 0)
		})
	}
}
