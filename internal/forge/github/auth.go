package github

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Credentials name a GitHub App. Empty fields fall back to
// REBASEBOT_GITHUB_APP_ID and REBASEBOT_GITHUB_APP_KEY. AppKey is a PEM
// key or the path of a file holding one.
type Credentials struct {
	AppID  string
	AppKey string
}

func (c Credentials) withEnv() Credentials {
	if c.AppID == "" {
		c.AppID = os.Getenv("REBASEBOT_GITHUB_APP_ID")
	}
	if c.AppKey == "" {
		c.AppKey = os.Getenv("REBASEBOT_GITHUB_APP_KEY")
	}
	return c
}

// tokens caches every token this process obtained, by host and, for an
// App, installation.
var tokens = struct {
	sync.Mutex
	plain map[string]string
	app   map[string]appToken
	inst  map[string]int64
}{plain: map[string]string{}, app: map[string]appToken{}, inst: map[string]int64{}}

type appToken struct {
	token   string
	expires time.Time
}

// Token returns a token that can act on repo. A GitHub App, when one is
// configured, mints an installation token for the repository's
// installation; otherwise GITHUB_TOKEN, GH_TOKEN or gh auth token
// --hostname <host> supply one. The token is cached for the process.
func Token(repo Repo, creds Credentials) (string, error) {
	creds = creds.withEnv()
	if creds.AppID != "" || creds.AppKey != "" {
		if creds.AppID == "" || creds.AppKey == "" {
			return "", errors.New("a GitHub App needs both its ID and its key: pass --github-app-id and --github-app-key, or set REBASEBOT_GITHUB_APP_ID and REBASEBOT_GITHUB_APP_KEY")
		}
		return installationToken(repo, creds)
	}
	for _, v := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if t := strings.TrimSpace(os.Getenv(v)); t != "" {
			return t, nil
		}
	}
	tokens.Lock()
	defer tokens.Unlock()
	if t, ok := tokens.plain[repo.Host]; ok {
		return t, nil
	}
	if gh, err := exec.LookPath("gh"); err == nil {
		if out, err := exec.Command(gh, "auth", "token", "--hostname", repo.Host).Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			t := strings.TrimSpace(string(out))
			tokens.plain[repo.Host] = t
			return t, nil
		}
	}
	return "", fmt.Errorf("no GitHub credentials for %s; set GITHUB_TOKEN or GH_TOKEN, pass --github-app-id and --github-app-key (or set REBASEBOT_GITHUB_APP_ID and REBASEBOT_GITHUB_APP_KEY), or log in with gh auth login --hostname %s", repo.Host, repo.Host)
}

// installationToken mints, or reuses, the token of the App installation
// on repo.
func installationToken(repo Repo, creds Credentials) (string, error) {
	tokens.Lock()
	defer tokens.Unlock()
	rest, _ := apiURLs(repo.Host)
	instKey := rest + "\x00" + creds.AppID + "\x00" + strings.ToLower(repo.FullName())
	id, ok := tokens.inst[instKey]
	jwt := ""
	if !ok {
		var err error
		if jwt, err = appJWT(creds, time.Now()); err != nil {
			return "", err
		}
		var inst struct {
			ID int64 `json:"id"`
		}
		if _, err := send("GET", rest+"/repos/"+repo.FullName()+"/installation", "Bearer "+jwt, nil, &inst); err != nil {
			return "", fmt.Errorf("GitHub App %s cannot act on %s; install it on the repository: %w", creds.AppID, repo.FullName(), err)
		}
		id = inst.ID
		tokens.inst[instKey] = id
	}
	tokKey := rest + "\x00" + creds.AppID + "\x00" + strconv.FormatInt(id, 10)
	if t, ok := tokens.app[tokKey]; ok && time.Until(t.expires) > 5*time.Minute {
		return t.token, nil
	}
	if jwt == "" {
		var err error
		if jwt, err = appJWT(creds, time.Now()); err != nil {
			return "", err
		}
	}
	var tok struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if _, err := send("POST", rest+"/app/installations/"+strconv.FormatInt(id, 10)+"/access_tokens", "Bearer "+jwt, struct{}{}, &tok); err != nil {
		return "", fmt.Errorf("GitHub App %s could not mint a token for %s: %w", creds.AppID, repo.FullName(), err)
	}
	if tok.Token == "" {
		return "", fmt.Errorf("GitHub App %s got an empty installation token for %s", creds.AppID, repo.FullName())
	}
	tokens.app[tokKey] = appToken{token: tok.Token, expires: tok.ExpiresAt}
	return tok.Token, nil
}

// appJWT is the RS256 token that authenticates as the App itself. It is
// backdated a minute for clock drift and lasts nine.
func appJWT(creds Credentials, now time.Time) (string, error) {
	key, err := appKey(creds.AppKey)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": creds.AppID})
	signed := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("cannot sign the GitHub App token: %w", err)
	}
	return signed + "." + enc.EncodeToString(sig), nil
}

// appKey reads the App's RSA key from PEM text or a file. Its messages
// never include the key.
func appKey(v string) (*rsa.PrivateKey, error) {
	data := []byte(v)
	what := "the GitHub App key"
	if !strings.Contains(v, "-----BEGIN") {
		b, err := os.ReadFile(v)
		if err != nil {
			return nil, fmt.Errorf("cannot read the GitHub App key file: %w", err)
		}
		data, what = b, "the GitHub App key file "+v
	}
	block, _ := pem.Decode(bytes.TrimSpace(data))
	if block == nil {
		return nil, fmt.Errorf("%s holds no PEM private key", what)
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an RSA private key", what)
	}
	return rk, nil
}

// GitEnv is the environment one git process needs to reach repo at
// remoteURL, the URL git contacts. For HTTPS it adds an Authorization
// header scoped to that host through GIT_CONFIG_COUNT, after any the
// caller already set, and turns off prompts. It writes no config file.
// Other transports use the caller's own keys and get nothing. Neither does
// another host than repo's, such as a mirror that insteadOf names.
func GitEnv(remoteURL string, repo Repo, creds Credentials) ([]string, error) {
	scheme, rest, ok := strings.Cut(remoteURL, "://")
	if !ok || !strings.EqualFold(scheme, "https") {
		return nil, nil
	}
	host := rest
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[i+1:]
	}
	if !strings.EqualFold(host, repo.Host) {
		return nil, nil
	}
	token, err := Token(repo, creds)
	if err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	n = max(n, 0)
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	key := "http.https://" + strings.ToLower(host) + "/.extraheader"
	// Reset any inherited extraheader (such as actions/checkout's in
	// .git/config) before setting ours, so git never sends two
	// Authorization headers.
	i, j := strconv.Itoa(n), strconv.Itoa(n+1)
	return []string{
		"GIT_CONFIG_COUNT=" + strconv.Itoa(n+2),
		"GIT_CONFIG_KEY_" + i + "=" + key,
		"GIT_CONFIG_VALUE_" + i + "=",
		"GIT_CONFIG_KEY_" + j + "=" + key,
		"GIT_CONFIG_VALUE_" + j + "=AUTHORIZATION: basic " + auth,
		"GIT_TERMINAL_PROMPT=0",
	}, nil
}
