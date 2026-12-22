package convert

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSecretsAreNotPrinted plants a value in every place a configuration
// can hold a secret, and looks for it in the report, the JSON document and
// the error.
func TestSecretsAreNotPrinted(t *testing.T) {
	t.Parallel()
	const pem = "-----BEGIN RSA PRIVATE KEY-----\nMIIplanted\n-----END RSA PRIVATE KEY-----"
	const curl = `$(curl -s -H "Authorization: Bearer planted" -u me:planted https://git.example/ref)`
	for name, src := range map[string]string{
		"key in place of its path":          "rebasebot " + base + "--github-app-key '" + pem + "'",
		"token in place of its path":        "rebasebot " + base + "--github-user-token planted",
		"token with a slash":                "rebasebot " + base + "--github-user-token abC/planted+x==",
		"token that starts with a slash":    "rebasebot " + base + "--github-user-token /planted+x/abC==",
		"token that looks like a path":      "rebasebot " + base + "--github-user-token /plantedA1b2C3d4E5f6G7h8I9j0K1l2",
		"token with a dot":                  "rebasebot " + base + "--github-user-token planted.x",
		"token in a default":                "rebasebot " + base + `--github-user-token "${T:-planted}"`,
		"token from a variable":             "T=planted\nrebasebot " + base + `--github-user-token "$T"`,
		"token from a file it writes":       "rebasebot " + base + "--github-user-token <(echo planted)",
		"cloner key":                        "rebasebot " + base + "--github-app-key /k --github-cloner-key planted/x",
		"key in a here-document":            "rebasebot " + base + "--github-app-key \"$(cat <<'K'\n" + pem + "\nK\n)\"",
		"webhook":                           "rebasebot " + base + "--slack-webhook https://hooks.slack.com/services/T0/B0/planted",
		"webhook without a scheme":          "rebasebot " + base + "--slack-webhook hooks.slack.com/services/T0/B0/planted",
		"webhook of another host":           "rebasebot " + base + "--slack-webhook https://chat.example.com/planted",
		"known form elsewhere":              "rebasebot " + base + "--working-dir ghs_planted0123456789",
		"credentials in a hook URL":         "rebasebot " + base + "--post-rebase-hook https://x:planted@example.com/h.sh",
		"literal beside a variable":         "rebasebot " + base + "--post-rebase-hook https://$U:planted@example.com/h.sh",
		"unknown flag":                      "rebasebot " + base + "--token=planted",
		"unknown flag and word":             "rebasebot " + base + "--password planted",
		"unknown short flag":                "rebasebot " + base + "-pplanted",
		"unknown word":                      "rebasebot --ignore-manual-label planted " + base,
		"unknown word with a variable":      "rebasebot --ignore-manual-label planted$X " + base,
		"unknown computed word":             "rebasebot " + base + "--ignore-manual-label " + curl,
		"lookup":                            "rebasebot --source up/app:" + curl + " --dest openshift/app:main --rebase bot/app:r",
		"lookup in a variable":              "V=" + curl + "\nrebasebot --source up/app:$V --dest openshift/app:main --rebase bot/app:r",
		"lookup with tags":                  "V=" + strings.Replace(curl, "git.example/ref", "git.example/refs/tags/", 1) + "\nrebasebot --source up/app:$V --dest openshift/app:main --rebase bot/app:r",
		"lookup with a variable of its own": "rebasebot --source up/app:$(PIN=planted ./pick) --dest openshift/app:main --rebase bot/app:r",
		"lookup in a here-document":         "rebasebot --source up/app:$(jq -r .ref <<'E'\nplanted\nE\n) --dest openshift/app:main --rebase bot/app:r",
		"here-string":                       "rebasebot --source up/app:$(jq -r .ref <<< planted) --dest openshift/app:main --rebase bot/app:r",
		"git with a header":                 "rebasebot --source up/app:$(git -c http.extraHeader='Authorization: planted' ls-remote x) --dest openshift/app:main --rebase bot/app:r",
		"condition":                         `if ` + curl[2:len(curl)-1] + `; then E=--dry-run; fi` + "\nrebasebot " + base + "$E",
		"condition on a flag":               "a=()\nif login --password planted; then a+=(--dry-run); fi\nrebasebot " + base + `"${a[@]}"`,
		"condition by &&":                   "a=()\nlogin --password planted && a+=(--dry-run)\nrebasebot " + base + `"${a[@]}"`,
		"condition on a token":              "[ \"$TOKEN\" = planted ] && E=--dry-run\nrebasebot " + base + "$E",
		"condition on a password":           "if [[ -n $A && $PASSWORD == planted ]]; then E=--dry-run; fi\nrebasebot " + base + "$E",
		"branch":                            "rebasebot --source up/app:main --dest openshift/app:main --rebase bot/app:$(login --password planted)",
		"script the job writes": "cat > /h.sh <<'E'\nset -e\ncurl -H 'Authorization: token planted' https://x > a.txt\ngit add a.txt\ngit commit -m 'UPSTREAM: <drop>: a'\nE\nrebasebot " +
			base + "--post-rebase-hook /h.sh",
		"variable in that script": "cat > /h.sh <<'E'\nset -e\nexport NPM_TOKEN=planted\nnpm i\ngit add a.txt\ngit commit -m 'UPSTREAM: <drop>: a'\nE\nrebasebot " +
			base + "--post-rebase-hook /h.sh",
		"variables of the job": "export NPM_TOKEN=planted GOPROXY=https://planted@x.example\nrebasebot " + base + "--update-go-modules --post-rebase-hook ./h.sh",
		"nested shell":         "bash -c 'rebasebot " + base + "--token planted'",
		"repository URL":       "rebasebot --source https://u:planted@example.com/a:b --dest o/a:m --rebase b/a:r",
		"destination":          "rebasebot --source u/a:b --dest $(login --password planted) --rebase b/a:r",
	} {
		for what, text := range everyOutput(t, src) {
			if i := strings.Index(text, "planted"); i >= 0 {
				t.Errorf("%s: the %s holds the secret: ...%s", name, what, text[max(0, i-120):min(len(text), i+40)])
			}
		}
	}
}

// everyOutput returns all a person or program can get from src.
func everyOutput(t *testing.T, src string) map[string]string {
	t.Helper()
	cmds, err := Read("job.sh", []byte(src), nil)
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	c, err := Convert(cmds[0])
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	checkPolicy(t, c)
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"report": c.Text(), "JSON": string(b)}
}

// TestPlainValuesStay guards against rules that hide what a maintainer
// needs to recognize the old job.
func TestPlainValuesStay(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]string{
		"rebasebot " + base + "--github-app-key /secrets/rebasebot/cloud-team-rebase-bot-key": "--github-app-key /secrets/rebasebot/cloud-team-rebase-bot-key",
		"rebasebot " + base + `--github-user-token "$HOME/.config/token"`:                     `cat "$HOME/.config/token"`,
		"rebasebot " + base + `--github-app-key "$KEY"`:                                       `--github-app-key "$KEY"`,
		"V=$(git ls-remote --heads https://github.com/up/app 'refs/heads/release-*' | sed 's|.*refs/heads/||' | sort -V | tail -n1)\nrebasebot --source up/app:$V --dest o/a:m --rebase b/a:r": "computes V=$(git ls-remote --heads https://github.com/up/app 'refs/heads/release-*' | sed 's|.*refs/heads/||' | sort -V | tail -n1)",
		"rebasebot " + base + "--exclude-commits 0123456789abcdef0123456789abcdef01234567":                                                                                                     "0123456789abcdef0123456789abcdef01234567",
		"if [[ $FORCE == true ]]; then E=--dry-run; fi\nrebasebot " + base + "$E":                                                                                                              "E is set under a condition ([[ $FORCE == true ]])",
		"[ \"$MODE\" = dry ] && E=--dry-run\nrebasebot " + base + "$E":                                                                                                                         `E is set under a condition ([ "$MODE" = dry ])`,
	} {
		c := convertShell(t, src)
		if text := strings.Join(strings.Fields(c.Text()), " "); !strings.Contains(text, strings.Join(strings.Fields(want), " ")) {
			t.Errorf("the report has no %q:\n%s", want, c.Text())
		}
	}
}
