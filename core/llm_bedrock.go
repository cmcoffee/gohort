package core

// AWS Bedrock support, as a thin shell around the Anthropic client.
//
// Bedrock serves Claude two ways. The older one (bedrock-runtime InvokeModel)
// has its own request envelope and AWS's binary event-stream framing for
// streaming; the newer one serves the ordinary Messages API at
// /anthropic/v1/messages with ordinary SSE. This file targets the second,
// which means the entire request builder, the SSE reader, the tool
// marshalling, and the cache-breakpoint logic in llm_anthropic.go are reused
// untouched. Only three things differ: where the request goes, how it is
// signed, and an "anthropic." prefix on the model id.
//
// Two auth paths, because Bedrock offers two and operators land on different
// ones. A bearer token goes in x-api-key exactly like a first-party key. AWS
// credentials require SigV4, implemented below against crypto/hmac rather than
// pulling in the AWS SDK — the whole signature is about eighty lines and the
// SDK is a very large tree to add for one signing routine.
//
// Credentials are resolved through `aws configure export-credentials` before
// falling back to the static credentials file, which is what makes SSO work
// without reimplementing the SSO token exchange: the CLI redeems the cached
// session for role credentials and gohort just signs with them. Because those
// expire (typically hourly), credentials are cached with their expiry and
// re-resolved shortly before it rather than captured once at startup.
//
// Deliberately NOT wired: no model-list browsing (Bedrock has no Models API),
// no server-side tools, no structured outputs. gohort uses none of those on
// the Anthropic path today, so nothing degrades; if that changes, the gap is
// per-provider, not per-call.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/snugforge/apiclient"
)

const (
	// bedrockService is the SigV4 service name. It is NOT "bedrock" — the
	// Messages-API endpoint signs as its own service, and signing with the
	// wrong name fails with a signature mismatch that reads like a bad
	// secret key, so it is worth stating plainly.
	bedrockService = "bedrock-mantle"

	// bedrockPathPrefix sits in front of the usual /v1/messages.
	bedrockPathPrefix = "/anthropic"

	// bedrockModelPrefix is the provider prefix Bedrock model ids carry:
	// "anthropic.claude-opus-5", not "claude-opus-5".
	bedrockModelPrefix = "anthropic."

	bedrockDefaultRegion = "us-east-1"
	bedrockDefaultModel  = "anthropic.claude-sonnet-5"
)

// awsCreds is a resolved set of AWS credentials. Session is empty for
// long-lived keys and populated for STS / SSO / assumed-role credentials.
type awsCreds struct {
	AccessKey string
	SecretKey string
	Session   string
	Source    string // where they came from, for the debug log only
}

// resolveAWSCreds resolves AWS credentials for the configured profile and
// returns them plus the moment they expire (zero = does not expire).
//
// explicit reports whether the operator NAMED a profile (admin UI / config) as
// opposed to leaving it to the environment. It changes the rules, and the
// distinction is the whole point of this function:
//
//   - Explicit profile: ambient AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY in
//     gohort's process environment are IGNORED, and a failure to resolve the
//     profile is an error rather than a fallback. Naming a profile is a
//     deliberate "use THIS identity" instruction; honouring stray env vars
//     over it, or quietly falling back to some other identity, produces the
//     worst possible failure — a 403 naming a role the operator never chose
//     and cannot find in any gohort setting. AWS's own chain puts env first,
//     but that ordering assumes no application-level profile setting exists.
//
//   - No profile: the usual chain — environment, then the CLI (which itself
//     implements the full AWS chain), then the static credentials file.
//
// The CLI step is what makes SSO, assumed roles, IMDS, and credential_process
// work: `aws configure export-credentials` resolves whatever the profile is
// configured for and hands back concrete keys. That is the officially
// supported way to feed credentials to a non-SDK tool, and it is why this
// does not need to implement the SSO token exchange itself.
func resolveAWSCreds(profile string, explicit bool) (awsCreds, time.Time, error) {
	if !explicit {
		if k, s := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"); k != "" && s != "" {
			return awsCreds{
				AccessKey: k,
				SecretKey: s,
				Session:   os.Getenv("AWS_SESSION_TOKEN"),
				Source:    "environment",
			}, time.Time{}, nil
		}
	}
	c, exp, err := awsCredsFromCLI(profile)
	if err == nil {
		return c, exp, nil
	}
	if explicit {
		// Do NOT fall back. The operator named a profile; signing as somebody
		// else because that profile could not be resolved is how you get a
		// denial that makes no sense against the configuration in front of you.
		// No trailing sentence about the token cache: awsCLIDiagnosis already
		// says that, with the user and HOME filled in, and said twice it reads
		// as two different remarks. Its own text ends in a period, so this one
		// does not add another.
		return awsCreds{}, time.Time{}, Error("bedrock: could not resolve AWS profile " + profile +
			" - " + err.Error() + " For SSO, run `aws sso login" + profileFlag(profile) + "`.")
	}
	Debug("[bedrock]: aws CLI credential export unavailable (%v), trying the static credentials file", err)
	if c, err := awsCredsFromFile(profile); err == nil {
		return c, time.Time{}, nil
	}
	return awsCreds{}, time.Time{}, Error("bedrock: no AWS credentials found, for SSO run `aws sso login" + profileFlag(profile) + "`, or set AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY, or configure a Bedrock bearer token as the API key")
}

// profileFlag renders the --profile argument for an error message, omitted
// when the default profile is in play.
func profileFlag(profile string) string {
	if profile == "" || profile == "default" {
		return ""
	}
	return " --profile " + profile
}

// awsCredsFromCLI shells out to `aws configure export-credentials`, which
// resolves the profile through the AWS SDK's own chain and prints concrete
// credentials as JSON. This is the SSO path: the CLI redeems the cached SSO
// token for role credentials, refreshing it if it can.
//
// An expired SSO session surfaces here as a non-zero exit with the CLI's own
// message, which already tells the operator to re-run `aws sso login`. That
// message is passed through rather than replaced, since it names the profile
// and the session.
func awsCredsFromCLI(profile string) (awsCreds, time.Time, error) {
	bin, err := exec.LookPath("aws")
	if err != nil {
		// Name the PATH that was searched. It is the SERVICE's, not the
		// operator's, and an aws that a human finds in their login shell is
		// routinely invisible here. "Not found" on its own sends somebody to
		// check an installation that is perfectly fine.
		return awsCreds{}, time.Time{}, Error("aws CLI not found in PATH (searched " + os.Getenv("PATH") + ")")
	}
	args := []string{"configure", "export-credentials", "--format", "process"}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	// Bounded: a token refresh does a network round trip, but this sits in
	// front of an LLM call and must not hang it indefinitely.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return awsCreds{}, time.Time{}, Error("aws configure export-credentials failed: " + msg + awsCLIDiagnosis(bin))
	}

	var out struct {
		Version         int    `json:"Version"`
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		SessionToken    string `json:"SessionToken"`
		Expiration      string `json:"Expiration"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return awsCreds{}, time.Time{}, Error("aws configure export-credentials returned unparseable output")
	}
	if out.AccessKeyID == "" || out.SecretAccessKey == "" {
		return awsCreds{}, time.Time{}, Error("aws configure export-credentials returned no credentials")
	}
	var expires time.Time
	if out.Expiration != "" {
		// Absent or unparseable expiry is treated as "no expiry" rather than
		// an error: the credentials themselves are valid, and a bad clock
		// should not take Bedrock down. Worst case is one 403 that the next
		// refresh clears.
		if t, err := time.Parse(time.RFC3339, out.Expiration); err == nil {
			expires = t
		}
	}
	src := "aws CLI"
	if profile != "" {
		src += " [" + profile + "]"
	}
	return awsCreds{
		AccessKey: out.AccessKeyID,
		SecretKey: out.SecretAccessKey,
		Session:   out.SessionToken,
		Source:    src,
	}, expires, nil
}

// exportCredsMinCLI is the aws-cli version that added
// `aws configure export-credentials`. Below it the subcommand does not exist
// and the CLI answers with its usage banner, which reaches the operator as a
// wall of subcommand names saying nothing about versions.
var exportCredsMinCLI = [2]int{2, 13}

// awsCLIDiagnosis returns the facts that separate "AWS refused" from "this
// process is not looking where you logged in", for appending to a failure.
//
// Built ONLY on the failure path. It costs an extra exec, and none of it is
// interesting while the thing works.
//
// Three facts, in the order they mislead:
//
//   - the BINARY, because LookPath searched the service's PATH, and the aws a
//     human finds in their own shell is often a different one or none at all;
//   - the VERSION, because export-credentials arrived in 2.13 and an older CLI
//     fails in a way that never mentions its age;
//   - the IDENTITY, because the SSO token cache is per-user under $HOME, so
//     `aws sso login` in one account's shell does not reach a service running
//     as another. This is the single most common cause and the hardest to see:
//     the operator's own login is genuinely fine.
func awsCLIDiagnosis(bin string) string {
	who := "?"
	if u, err := user.Current(); err == nil {
		who = u.Username
	}
	ver, haveVer := awsCLIVersion(bin)
	shown := ver
	if !haveVer {
		shown = "version unknown"
	}
	out := " [aws=" + bin + " " + shown + ", running as " + who + ", HOME=" + os.Getenv("HOME") + "]"
	if haveVer && awsCLITooOld(ver) {
		return out + ". That CLI predates " +
			strconv.Itoa(exportCredsMinCLI[0]) + "." + strconv.Itoa(exportCredsMinCLI[1]) +
			", which is where `aws configure export-credentials` was added: upgrade the CLI, the credentials are not the problem."
	}
	return out + ". SSO tokens are cached per-user under $HOME/.aws/sso/cache, so `aws sso login` in another account's shell never reaches this process."
}

// awsCLIVersion runs `aws --version` and returns the reported version, e.g.
// "aws-cli/2.4.18". Reports false when the probe fails or the output does not
// carry one, so a caller says "version unknown" rather than inventing one.
//
// The banner goes to stdout on v2 and stderr on some v1 builds, so both are
// read: a diagnosis that misses the version on the exact CLI whose age is the
// problem would be worse than useless.
func awsCLIVersion(bin string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Stdout, cmd.Stderr = &buf, &buf
	_ = cmd.Run() // a non-zero exit that still printed the banner is usable
	for _, f := range strings.Fields(buf.String()) {
		if strings.HasPrefix(f, "aws-cli/") {
			return f, true
		}
	}
	return "", false
}

// awsCLITooOld reports whether a version string from awsCLIVersion is below
// exportCredsMinCLI. An unparseable version is NOT called too old: guessing
// wrong here sends somebody to upgrade a CLI that was never the problem.
func awsCLITooOld(ver string) bool {
	parts := strings.SplitN(strings.TrimPrefix(ver, "aws-cli/"), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	if major != exportCredsMinCLI[0] {
		return major < exportCredsMinCLI[0]
	}
	return minor < exportCredsMinCLI[1]
}

// bedrockAuth is how a Bedrock client signs: with a bearer token, or with AWS
// credentials, a key pair it is given (keys, the tier's key when it is one)
// or else the machine's, under profile.
type bedrockAuth struct {
	bearer, profile string
	keys            *awsCreds
	// billRole, billKey and billShared bill each person separately (see
	// bedrockBilling); billRole blank is off.
	billRole, billKey, billShared string
}

// creds are the AWS credentials a, without a bearer token, signs with,
// resolved now so a misconfigured box fails at build with a clear message
// rather than on the first chat turn; nil with a bearer token.
func (a bedrockAuth) creds() (*bedrockCreds, error) {
	if a.bearer != "" {
		return nil, nil
	}
	if a.keys != nil {
		return &bedrockCreds{cur: *a.keys}, nil
	}
	c := &bedrockCreds{profile: bedrockProfile(a.profile), explicit: a.profile != ""}
	if _, err := c.get(); err != nil {
		return nil, err
	}
	return c, nil
}

// bedrockCreds caches resolved credentials and re-resolves them when they are
// close to expiring. Static keys never expire and are resolved once; SSO and
// assumed-role credentials are typically good for an hour, so a long-running
// gohort has to refresh rather than sign with a dead session.
type bedrockCreds struct {
	mu sync.Mutex
	// profile is the resolved profile name; explicit records whether it was
	// NAMED by the operator rather than inherited from AWS_PROFILE. See
	// resolveAWSCreds — an explicit profile suppresses every fallback.
	profile  string
	explicit bool
	cur      awsCreds
	expires  time.Time
}

// credRefreshMargin is how far ahead of expiry a refresh is triggered. Wide
// enough to cover a slow CLI round trip plus clock skew between this host and
// AWS, since signing with credentials that expire mid-flight fails the whole
// request.
const credRefreshMargin = 5 * time.Minute

func (c *bedrockCreds) get() (awsCreds, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fresh := c.cur.AccessKey != "" &&
		(c.expires.IsZero() || time.Now().Before(c.expires.Add(-credRefreshMargin)))
	if fresh {
		return c.cur, nil
	}
	creds, expires, err := resolveAWSCredsFn(c.profile, c.explicit)
	if err != nil && awsSignInExpired(err) && refreshAWSSignIn() {
		creds, expires, err = resolveAWSCredsFn(c.profile, c.explicit)
	} else if err != nil && !awsSignInExpired(err) && strings.TrimSpace(os.Getenv(AWSAuthRefreshEnv)) != "" {
		// The sign-in runs only for an expired one, by the CLI's words.
		Debug("[bedrock] credentials failed, but not as an expired sign-in, so %s was not run: %v", AWSAuthRefreshEnv, err)
	}
	if err != nil {
		return awsCreds{}, err
	}
	c.cur, c.expires = creds, expires
	if expires.IsZero() {
		Debug("[bedrock]: credentials from %s (no expiry)", creds.Source)
	} else {
		Debug("[bedrock]: credentials from %s, expire %s", creds.Source, expires.Format(time.RFC3339))
	}
	return creds, nil
}

// resolveAWSCredsFn is resolveAWSCreds, a variable so a test can stand in for
// the AWS CLI.
var resolveAWSCredsFn = resolveAWSCreds

// --- signing in again ---------------------------------------------------------
//
// An SSO session ends (eight hours by default, as the organisation sets it),
// and then only a person can sign in again: `aws sso login` opens a browser.
// GOHORT_AWS_AUTH_REFRESH names that command, as the operator would type it
// (e.g. "aws sso login --profile work"). When resolving credentials fails
// because the sign-in expired, it is run once and the credentials resolved
// again, so the call waits for the sign-in rather than failing. Unset, nothing
// runs and the error says to sign in, as before.
//
// One sign-in at a time for the whole process: every tier and every call that
// finds the session expired while one is open waits for it. A sign-in that
// fails or is abandoned is not started again for awsSignInCooldown, so a
// browser does not open on every call while nobody is there.

// AWSAuthRefreshEnv is the variable naming the sign-in command.
const AWSAuthRefreshEnv = "GOHORT_AWS_AUTH_REFRESH"

const (
	// awsSignInTimeout is how long a sign-in may wait for its person.
	awsSignInTimeout = 5 * time.Minute
	// awsSignInCooldown is how long after a failed sign-in none is started.
	awsSignInCooldown = 5 * time.Minute
	// awsSignInFresh is how recent a successful sign-in must be for a
	// caller that waited on it to retry without starting another.
	awsSignInFresh = time.Minute
)

var awsSignIn struct {
	sync.Mutex
	lastOK, lastFail time.Time
	lastSaid         time.Time // when a skipped sign-in was last explained
}

// runAWSSignIn runs the sign-in command, logging what it prints as it prints
// it: on a machine with no browser, `aws sso login --no-browser` prints the
// address and code to open elsewhere, and the log is where they are found.
var runAWSSignIn = func(ctx context.Context, command string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	done := make(chan struct{})
	// Its last lines ride on a failure, so the reason sits in the warning
	// itself rather than lines above it: "exit status 255" alone says
	// nothing about what the CLI disliked.
	var last []string
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			if line := strings.TrimSpace(sc.Text()); line != "" {
				Log("[bedrock] sign-in: %s", line)
				if last = append(last, line); len(last) > 3 {
					last = last[1:]
				}
			}
		}
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil && len(last) > 0 {
		return fmt.Errorf("%v: %s", err, strings.Join(last, " / "))
	}
	return err
}

// awsSignInExpired reports whether err is the CLI saying the SSO sign-in has
// run out or never happened, the failures a sign-in fixes. It matches the
// CLI's words, not gohort's: every resolve error here ends by suggesting
// `aws sso login`, so "sso login" in the text says nothing (a missing aws
// CLI would otherwise open a sign-in).
func awsSignInExpired(err error) bool {
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "sso") {
		return false
	}
	for _, w := range []string{"expired", "invalid", "does not exist"} {
		if strings.Contains(msg, w) {
			return true
		}
	}
	return false
}

// refreshAWSSignIn runs GOHORT_AWS_AUTH_REFRESH, or waits for the one already
// running, and reports whether resolving again is worth trying.
func refreshAWSSignIn() bool {
	command := strings.TrimSpace(os.Getenv(AWSAuthRefreshEnv))
	awsSignIn.Lock()
	defer awsSignIn.Unlock()
	now := time.Now()
	// The reasons nothing runs, said once in a while: each was silent, so an
	// operator who set the command saw neither a sign-in nor why not.
	say := func(format string, args ...any) {
		if now.Sub(awsSignIn.lastSaid) >= awsSignInCooldown {
			awsSignIn.lastSaid = now
			Log("%s", fmt.Sprintf(format, args...))
		}
	}
	if command == "" {
		say("[bedrock] the AWS sign-in has expired, and %s is not set in gohort's own environment (a service does not read your shell's): sign in by hand, or set it where gohort starts", AWSAuthRefreshEnv)
		return false
	}
	if now.Sub(awsSignIn.lastOK) < awsSignInFresh {
		return true // a sign-in finished while this call waited for it
	}
	if now.Sub(awsSignIn.lastFail) < awsSignInCooldown {
		say("[bedrock] the AWS sign-in has expired; the last sign-in failed at %s, so the next is tried after %s", awsSignIn.lastFail.Format("15:04:05"), awsSignIn.lastFail.Add(awsSignInCooldown).Format("15:04:05"))
		return false
	}
	Log("[bedrock] the AWS sign-in has expired: running %s (%s), waiting up to %s for it", AWSAuthRefreshEnv, command, awsSignInTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), awsSignInTimeout)
	defer cancel()
	started := time.Now()
	if err := runAWSSignIn(ctx, command); err != nil {
		awsSignIn.lastFail = time.Now()
		Warn("[bedrock] AWS sign-in did not complete after %s: %v. Not tried again for %s; sign in by hand meanwhile.",
			time.Since(started).Round(time.Second), err, awsSignInCooldown)
		return false
	}
	awsSignIn.lastOK = time.Now()
	Log("[bedrock] AWS sign-in completed in %s", time.Since(started).Round(time.Second))
	return true
}

// awsCredsFromFile reads ~/.aws/credentials (or $AWS_SHARED_CREDENTIALS_FILE)
// for the named profile, defaulting to "default". Static keys only: a profile
// configured for SSO has no keys here, which is what the CLI step above is for.
//
// Hand-parsed rather than run through snugforge/cfg because that store owns a
// file it can also write, and this one belongs to the AWS CLI: gohort has no
// business rewriting it, and a parser that cannot write cannot corrupt it.
func awsCredsFromFile(profile string) (awsCreds, error) {
	path := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return awsCreds{}, err
		}
		path = filepath.Join(home, ".aws", "credentials")
	}
	f, err := os.Open(path)
	if err != nil {
		return awsCreds{}, err
	}
	defer f.Close()

	want := profile
	if want == "" {
		want = "default"
	}

	var in bool
	out := awsCreds{Source: path + " [" + want + "]"}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			// A profile in this file may be written either bare or with a
			// "profile " prefix depending on which AWS tool wrote it.
			name := strings.TrimSpace(strings.Trim(line, "[]"))
			name = strings.TrimPrefix(name, "profile ")
			in = name == want
			continue
		}
		if !in {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch strings.TrimSpace(key) {
		case "aws_access_key_id":
			out.AccessKey = strings.TrimSpace(value)
		case "aws_secret_access_key":
			out.SecretKey = strings.TrimSpace(value)
		case "aws_session_token":
			out.Session = strings.TrimSpace(value)
		}
	}
	if err := scan.Err(); err != nil {
		return awsCreds{}, err
	}
	if out.AccessKey == "" || out.SecretKey == "" {
		return awsCreds{}, Error(fmt.Sprintf("bedrock: profile %q in %s has no credentials", want, path))
	}
	return out, nil
}

// bedrockRegion picks the region: explicit config first, then the two
// environment variables the AWS tools set, then a default. Region is part of
// both the hostname and the signature, so a wrong one fails at the signature
// rather than with a DNS error.
func bedrockRegion(configured string) string {
	if configured != "" {
		return configured
	}
	r, _ := BedrockBlankRegion()
	return r
}

// BedrockBlankRegion is the region a Bedrock tier with no region of its own
// calls on this host, and what decided it: "$AWS_REGION",
// "$AWS_DEFAULT_REGION", or "gohort's default". The admin form shows it in a blank
// region box, so two tiers that look the same there cannot be calling
// different regions unseen.
func BedrockBlankRegion() (region, from string) {
	switch {
	case os.Getenv("AWS_REGION") != "":
		return os.Getenv("AWS_REGION"), "$AWS_REGION"
	case os.Getenv("AWS_DEFAULT_REGION") != "":
		return os.Getenv("AWS_DEFAULT_REGION"), "$AWS_DEFAULT_REGION"
	}
	return bedrockDefaultRegion, "gohort's default"
}

// bedrockEndpointHost returns the Messages-API Bedrock hostname for a region.
//
// Not every region AWS documents for Claude on Bedrock actually has one of
// these hosts: the published region table describes where the service is
// reachable via routing, and the regional endpoint exists in a subset. A
// region without one fails as a DNS error, which reads like a network problem
// rather than a configuration one — hence CheckBedrockEndpoint below, so the
// admin connectivity test can say what is actually wrong. us-west-1 is the
// one that catches people out: N. California has no endpoint, us-west-2 does.
func bedrockEndpointHost(region string) string {
	return fmt.Sprintf("bedrock-mantle.%s.api.aws", bedrockRegion(region))
}

// bedrockProfile picks the AWS profile: explicit config first, then the
// environment, then empty (which lets the AWS tooling pick its own default).
// Configurable rather than env-only because gohort usually runs as a service:
// requiring a unit-file edit and a daemon-reload to change profile, when the
// region next to it is a form field, is the kind of asymmetry that wastes an
// afternoon. Credentials themselves stay out of the config, in the AWS chain.
func bedrockProfile(configured string) string {
	if configured != "" {
		return configured
	}
	return os.Getenv("AWS_PROFILE")
}

// bedrockModelID applies the provider prefix Bedrock expects, leaving a model
// that already carries one alone. Inference-profile ids ("us.anthropic....",
// "global.anthropic....") contain the prefix mid-string, so the test is
// contains-not-prefix: prepending to those would produce a name Bedrock
// rejects with a confusing "model not found".
//
// The region-prefixed form is not exotic. Plenty of accounts route Claude
// through a US/EU inference profile and DENY the bare id, which surfaces as a
// 403 on bedrock-mantle:CreateInference rather than anything mentioning the
// model — so "us.anthropic.claude-opus-4-8" being passed through untouched is
// load-bearing, not a nicety.
func bedrockModelID(model string) string {
	// TRIMMED FIRST. This value is pasted into a form by a human, and an ARN
	// is long enough that it is pasted rather than typed - so it arrives with
	// a leading space or a trailing newline often enough to matter. Untrimmed,
	// " arn:aws:..." fails the arn: test below, fails the contains-test too
	// (an application profile's id says nothing about anthropic), and is
	// handed to Bedrock as "anthropic. arn:aws:..." - which comes back as "the
	// provided model identifier is invalid" and names nothing a reader can act
	// on, least of all a space they cannot see in the field.
	model = strings.TrimSpace(model)
	if model == "" {
		return bedrockDefaultModel
	}
	// An ARN is already fully qualified and never takes a prefix. An
	// APPLICATION inference profile is named by ARN and its id is opaque -
	// nothing in it says "anthropic" - so the contains-test below would miss
	// it and prepend, turning a valid ARN into a name Bedrock cannot resolve.
	// That is the shape an account takes when somebody moves you off the
	// system profiles onto one of their own.
	if strings.HasPrefix(model, "arn:") {
		return model
	}
	if strings.Contains(model, bedrockModelPrefix) {
		return model
	}
	return bedrockModelPrefix + model
}

// ValidateModelID reports what is wrong with a model id somebody typed, or nil.
//
// It exists because AWS answers this badly. A model id carrying invisible
// rubbish comes back as "The provided model identifier is invalid" or, worse,
// "Your account is not authorized to invoke this API operation" - which sends
// the reader to their IAM policy when the actual fault is three characters on
// the end of a text field. One evening was spent on exactly that.
//
// The specific case worth catching by name is ANSI residue. An ARN is long
// enough to be copied rather than typed, and copying it out of coloured
// terminal output brings the escape codes along: the ESC byte is usually
// stripped somewhere on the way, leaving a bare "[1m" that looks like nothing
// and reads as part of the id.
//
// Lives beside bedrockModelID because the charset rule below is Bedrock's, and
// that is the function that already knows what a model id may look like. The
// control-character half applies to any provider, since none of them accept
// one.
func ValidateModelID(provider, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil // "not set" is a valid state everywhere; it is not this function's business
	}
	// ANSI residue first, because it has a cause worth naming. Checked before
	// the charset rule so the reader is told what it IS rather than which
	// bracket offended.
	if i := ansiResidueAt(model); i >= 0 {
		return Error("that value has terminal formatting in it (\"" + model[i:min(i+4, len(model))] +
			"...\"), which happens when text is copied out of coloured terminal output. " +
			"Copy it from a plain-text source - a config file, or the output of a command piped to a file - or retype it.")
	}
	for _, r := range model {
		if r < 0x20 || r == 0x7f {
			return Error("that value contains a control character, which no model id has. Retype it rather than pasting.")
		}
	}
	if provider != "bedrock" {
		return nil // other providers have their own vocabularies; this one is Bedrock's
	}
	for i, r := range model {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' ||
			r == '.' || r == '-' || r == '_' || r == ':' || r == '/' {
			continue
		}
		return Error("a Bedrock model id or ARN is made of letters, digits and . - _ : / only, and this one has " +
			strconv.QuoteRune(r) + " at position " + strconv.Itoa(i) + ".")
	}
	return nil
}

// ansiResidueAt finds a "[<digits>m" sequence, with or without the ESC that
// should precede it, and returns where it starts.
//
// Without the ESC because that is the shape this actually arrives in: the
// escape byte is stripped by a clipboard, a form field or a JSON round-trip,
// and what survives is the part that looks like text.
func ansiResidueAt(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			return i
		}
		if s[i] != '[' {
			continue
		}
		j := i + 1
		for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == ';') {
			j++
		}
		// At least one digit, closed by a CSI final byte. "[1m" and "[0;32m"
		// qualify; "[foo]" does not, and neither does a lone bracket.
		if j > i+1 && j < len(s) && (s[j] == 'm' || s[j] == 'K' || s[j] == 'J') {
			return i
		}
	}
	return -1
}

// newBedrockLLM builds an LLM speaking the Messages API to Bedrock. bearer is
// a Bedrock bearer token and may be empty, in which case AWS credentials are
// resolved and requests are SigV4-signed. endpoint overrides the derived host
// for a private link or a VPC endpoint; it is a host, not a URL.
func newBedrockLLM(auth bedrockAuth, model, region, endpoint string, api *apiclient.APIClient) (LLM, error) {
	bearer := auth.bearer
	configured := region
	region = bedrockRegion(region)

	host := endpoint
	if host == "" {
		host = bedrockEndpointHost(region)
	}
	// Tolerate an operator pasting a full URL into a host field.
	host = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://"), "/")
	// The HOST is where the call actually goes; see the note in the runtime
	// client for why the region setting is not always what decides it.
	Debug("[bedrock] model=%s host=%s %s", bedrockModelID(model), host,
		bedrockRegionNote(configured, region, endpoint))

	if api == nil {
		api = &apiclient.APIClient{
			VerifySSL:      true,
			ConnectTimeout: llmConnectTimeout(),
			RequestTimeout: llmRequestTimeout(),
		}
	}
	api.Server = host

	// Resolved once up front (see bedrockAuth.creds); later calls only
	// re-resolve near expiry.
	provider, err := auth.creds()
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		Debug("[bedrock]: using bearer-token auth (region=%s)", region)
	}
	billing := auth.billing(provider, region)

	// AuthFunc runs at send time, after doRequest has attached the body and
	// GetBody, which is what makes SigV4 possible here at all: the signature
	// covers a hash of the payload, so it cannot be computed when the request
	// is first built.
	api.AuthFunc = func(req *http.Request) {
		req.Header.Set("anthropic-version", anthropicAPIVersion)
		if bearer != "" {
			req.Header.Set("x-api-key", bearer)
			return
		}
		var payload []byte
		if req.GetBody != nil {
			if rc, err := req.GetBody(); err == nil {
				payload, _ = io.ReadAll(rc)
				rc.Close()
			}
		}
		creds, err := billing.callCreds(req.Context(), provider)
		if err != nil {
			Debug("[bedrock]: credential refresh failed, sending unsigned: %v", err)
			return
		}
		if err := signAWSV4(req, payload, creds, region, bedrockService, time.Now().UTC()); err != nil {
			// Send unsigned rather than silently hanging: Bedrock answers
			// with a 403 naming the problem, which is a better diagnostic
			// than a request that never leaves.
			Debug("[bedrock]: SigV4 signing failed, sending unsigned: %v", err)
		}
	}

	return &anthropicClient{
		apiKey:      bearer,
		model:       bedrockModelID(model),
		api:         api,
		pathPrefix:  bedrockPathPrefix,
		hoistSystem: true,
		bedrock:     &bedrockControl{region: region, bearer: bearer, creds: provider},
	}, nil
}

// signAWSV4 signs req in place using AWS Signature Version 4.
//
// The steps are fixed by AWS and the order matters everywhere: headers are
// signed lowercased and sorted, the signed-header list must match the headers
// actually sent, and the payload hash is of the exact bytes on the wire. A
// mismatch anywhere returns 403 with "signature we calculated does not match",
// which names none of these.
func signAWSV4(req *http.Request, payload []byte, creds awsCreds, region, service string, now time.Time) error {
	if creds.AccessKey == "" || creds.SecretKey == "" {
		return Error("bedrock: incomplete AWS credentials")
	}

	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := hex.EncodeToString(sha256sum(payload))

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.Session != "" {
		req.Header.Set("X-Amz-Security-Token", creds.Session)
	}

	// Sign the small fixed set rather than every header present. Anything not
	// listed here is excluded from the signature, so a proxy that adds a
	// header in flight cannot invalidate it.
	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	// Content-Type is signed when there is one: a GET has none, and a
	// signed header with no value is not what AWS computes.
	if req.Header.Get("Content-Type") != "" {
		signed = append(signed, "content-type")
	}
	if creds.Session != "" {
		signed = append(signed, "x-amz-security-token")
	}
	sort.Strings(signed)

	var canonHeaders strings.Builder
	for _, h := range signed {
		value := req.Header.Get(h)
		if h == "host" {
			value = host
		}
		canonHeaders.WriteString(h)
		canonHeaders.WriteString(":")
		canonHeaders.WriteString(strings.TrimSpace(value))
		canonHeaders.WriteString("\n")
	}
	signedHeaders := strings.Join(signed, ";")

	path := sigv4CanonicalPath(req.URL.EscapedPath())
	canonicalRequest := strings.Join([]string{
		req.Method,
		path,
		sigv4CanonicalQuery(req.URL.Query()),
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := strings.Join([]string{dateStamp, region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(sha256sum([]byte(canonicalRequest))),
	}, "\n")

	key := hmacSHA256([]byte("AWS4"+creds.SecretKey), dateStamp)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	key = hmacSHA256(key, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKey, scope, signedHeaders, signature))
	return nil
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func sha256sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// --- saying what AWS will not -------------------------------------------
//
// AWS words its errors for somebody holding the API reference, and the one
// that costs the most time here is the inference-profile refusal: it names a
// concept ("on-demand throughput", "an inference profile") without naming the
// field, so the operator reads a correct sentence and still does not know that
// the Model box needs three characters added to the front of it.
//
// Appended, never substituted. AWS's own wording is what a search finds and
// what a support case quotes, so removing it would trade one kind of stuck for
// another.

// bedrockHint returns a sentence to append to an AWS message, or "" when there
// is nothing useful to add.
//
// model is what was sent, so the hint can name the exact string to use rather
// than describing the shape of one.
func bedrockHint(model, msg string) string {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "on-demand throughput isn") || strings.Contains(low, "inference profile"):
		// The model is served only through a cross-region inference profile,
		// whose id is the model id with a region-group prefix. gohort does not
		// add one on its own: which group is right (us, eu, apac, global)
		// depends on the account, and guessing wrong fails identically.
		return "This model is only served through a cross-region inference profile, so the Model setting needs the region-group prefix: try \"us." +
			strings.TrimPrefix(model, "us.") + "\" (or eu./apac./global., whichever your account is enabled for) under Admin -> LLMs."
	case strings.Contains(low, "not authorized") && strings.Contains(low, "foundation-model/"):
		// TWO different situations wear this same refusal, and telling somebody
		// the wrong one costs more than saying nothing.
		//
		// If the configured model is ALREADY a profile, the foundation-model
		// ARN in the message is not what gohort asked for: AWS expands a
		// cross-region profile and authorizes against the underlying model in
		// EVERY region the profile can route to, so the region in that ARN is
		// one of the profile's members and not where the call went. The policy
		// grants the profile and not all of its members. Nothing in gohort can
		// fix that, and telling the reader to change a model id that is already
		// right sends them to the one place with no answer in it.
		if bedrockIsProfile(model) {
			hint := "gohort asked for the inference profile \"" + model + "\", not that model id"
			if r := bedrockARNRegion(msg); r != "" {
				hint += ": AWS expands a cross-region profile and authorizes against the underlying model in every region it can route to, and " +
					r + " is one of those members rather than where this call went"
			}
			// Say only what the refusal PROVES. This used to read "the policy
			// grants the profile but not all of its member regions", which is
			// one of the shapes that produces this message - and the sentence
			// was written from an account that had exactly that shape. A role
			// granted NOTHING fails identically, and so does an account whose
			// roles are scoped to their own APPLICATION inference profiles,
			// which refuses every system profile this same way. Asserting a
			// partial grant sends somebody auditing member regions for an
			// action that was never granted at all. Every shape lands on the
			// same fix, so name the fix and not the cause.
			return endSentence(hint + ". The action has to be granted on the foundation-model ARN in every member region" +
				" the profile can route to, and on the inference-profile ARN itself - an AWS policy change, not a gohort setting." +
				" Do not assume the profile itself is allowed: a role granted none of these fails identically, and" +
				" `aws bedrock-runtime invoke-model --model-id " + model + "` fails the same way outside gohort if the grant is the problem")
		}
		// Otherwise the model id really is bare, and that is the config error.
		hint := "The resource in that ARN is a bare foundation-model id"
		if r := bedrockARNRegion(msg); r != "" {
			hint += " in " + r
		}
		hint += ". An account that routes Claude through an inference profile grants the profile, not the model, so the call is refused before the policy is even the question:" +
			" set Model to \"us." + strings.TrimPrefix(model, "us.") + "\" under Admin -> LLMs"
		if r := bedrockARNRegion(msg); r != "" {
			hint += ", and check the AWS region on that same tier - the call went to " + r + ", which each tier sets for itself"
		}
		return endSentence(hint)
	case strings.Contains(low, "createinference") && strings.Contains(low, "not authorized"):
		// The other half of the same confusion: the account grants one Bedrock
		// API and not the other, and the refusal names an IAM action rather
		// than the switch that picks between them.
		return "That is the Messages-API permission. If your role grants bedrock:InvokeModel instead, set Bedrock API to \"Converse\" (or \"InvokeModel\") under Admin -> LLMs."
	}
	return ""
}

// sigv4CanonicalQuery is the query as SigV4 wants it: each name and value
// encoded as sigv4EncodeSegment does, sorted by name and then value.
func sigv4CanonicalQuery(q url.Values) string {
	var pairs [][2]string
	for k, vs := range q {
		for _, v := range vs {
			pairs = append(pairs, [2]string{sigv4EncodeSegment(k), sigv4EncodeSegment(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i][0] != pairs[j][0] {
			return pairs[i][0] < pairs[j][0]
		}
		return pairs[i][1] < pairs[j][1]
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p[0] + "=" + p[1]
	}
	return strings.Join(out, "&")
}

// sigv4CanonicalPath is the path as SigV4 wants it in the canonical request:
// each segment URI-encoded ONE MORE TIME than it appears on the wire.
//
// AWS documents this as "each path segment must be URI-encoded twice" (S3
// excepted). The path we send is already encoded once, so the canonical form
// encodes it again: a "%3A" on the wire is "%253A" in the string AWS signs.
//
// This was invisible for as long as no model id contained a character that
// needed escaping. "us.anthropic.claude-opus-5" escapes to itself, so encoding
// it once and twice gave byte-identical results and signing EscapedPath was
// indistinguishable from doing this properly. An inference-profile ARN is the
// first id with a colon and a slash in it, and AWS answered with a signature
// mismatch and the canonical string it expected - which is what this is built
// from.
//
// Separators stay separators: the segments are encoded, the slashes between
// them are not.
func sigv4CanonicalPath(escaped string) string {
	if escaped == "" {
		return "/"
	}
	parts := strings.Split(escaped, "/")
	for i, p := range parts {
		parts[i] = sigv4EncodeSegment(p)
	}
	return strings.Join(parts, "/")
}

// sigv4EncodeSegment percent-encodes everything RFC 3986 does not call
// unreserved, which is a stricter set than url.PathEscape uses: PathEscape
// leaves ":" and "@" and "&" alone because a path segment may legally hold
// them, and AWS's canonicalization encodes them anyway. A "%" already in the
// string becomes "%25", which is what makes this the SECOND encoding.
func sigv4EncodeSegment(seg string) string {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// bedrockIsProfile reports whether the configured model names an inference
// profile rather than a foundation model.
//
// A system profile carries a region-group prefix ("us.", "eu.", "apac.",
// "global."); an application profile is named by ARN. Either way the call is
// already asking for a profile, which changes what a foundation-model refusal
// means entirely.
func bedrockIsProfile(model string) bool {
	if strings.HasPrefix(model, "arn:") {
		return strings.Contains(model, ":inference-profile/") ||
			strings.Contains(model, ":application-inference-profile/")
	}
	for _, p := range []string{"us.", "eu.", "apac.", "global."} {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

// ---- the model behind an id, and its window ------------------------------
//
// Bedrock has no call that says how large a model's window is, so a Bedrock
// client read as 200K whatever it ran, though every current Claude model has
// 1M. The model's id says which model it is ("us.anthropic.claude-sonnet-5-5-
// v1:0"), and that is enough. An APPLICATION inference profile is named by an
// ARN that says nothing about its model, and there Bedrock is asked once which
// model the profile runs.

// bedrockControl is what a Bedrock client needs to ask Bedrock's control
// plane (bedrock.{region}.amazonaws.com) about a model: the region and how to
// sign. The control plane is always the region's, whatever Endpoint the chat
// calls go to.
type bedrockControl struct {
	region string
	bearer string
	creds  *bedrockCreds
}

// bedrockControl is the control-plane handle this config signs with.
func (cfg LLMProviderConfig) bedrockControl() (*bedrockControl, error) {
	creds, err := cfg.bedrockAuth().creds()
	if err != nil {
		return nil, err
	}
	return &bedrockControl{region: bedrockRegion(cfg.Region), bearer: cfg.APIKey, creds: creds}, nil
}

func (b *bedrockControl) host() string {
	return fmt.Sprintf("https://bedrock.%s.amazonaws.com", b.region)
}

// sign authorizes a control-plane GET: the bearer token, or SigV4 as the
// "bedrock" service.
func (b *bedrockControl) sign(req *http.Request) {
	if b.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+b.bearer)
		return
	}
	if b.creds == nil {
		return
	}
	c, err := b.creds.get()
	if err != nil {
		return
	}
	// Content-Type is among the headers SigV4 signs here; a GET has none, so
	// it is set rather than signed as blank.
	req.Header.Set("Content-Type", "application/json")
	signAWSV4(req, nil, c, b.region, bedrockRuntimeService, time.Now().UTC())
}

// claudeWindowRE reads the family and version out of a Claude model id in
// any form Bedrock takes ("anthropic.claude-sonnet-5-5", "us.anthropic.claude-
// opus-4-6-v1:0", a foundation-model ARN). The minor version is one or two
// digits, so a dated id ("claude-sonnet-4-20250514") reads as 4, not as
// 4.20250514.
var claudeWindowRE = regexp.MustCompile(`claude-(opus|sonnet|haiku|fable|mythos)-(\d+)(?:-(\d{1,2}))?(?:\D|$)`)

// claudeIDWindow is the window of the Claude model an id names, or 0 where
// the id names none known to have more than 200K. 1M from Opus and Sonnet
// 4.6, from Haiku 5, and on every Fable and Mythos; a later version of a
// family is taken to keep it, so a new model needs no entry here. Haiku 4.5
// and the older models are 0, and get the 200K every Claude model has.
func claudeIDWindow(id string) int {
	m := claudeWindowRE.FindStringSubmatch(strings.ToLower(id))
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[2])
	minor, _ := strconv.Atoi(m[3])
	switch m[1] {
	case "fable", "mythos":
		return 1_000_000
	case "haiku":
		if major >= 5 {
			return 1_000_000
		}
	default:
		if major >= 5 || (major == 4 && minor >= 6) {
			return 1_000_000
		}
	}
	return 0
}

// isApplicationProfile reports whether model is an application inference
// profile's ARN, the one form of id that does not say its model.
func isApplicationProfile(model string) bool {
	return strings.HasPrefix(model, "arn:") && strings.Contains(model, ":application-inference-profile/")
}

// window is the window of the model a Bedrock id names, 0 while it is not
// known: read from the id where it says, and for an application profile from
// the model the profile runs, asked of Bedrock in the background
// (lookupWindow). Nil-safe: with no control-plane handle only the id is read.
func (b *bedrockControl) window(model string) int {
	if w := claudeIDWindow(model); w > 0 || b == nil || !isApplicationProfile(model) {
		return w
	}
	return lookupWindow("bedrock\x00"+b.region+"\x00"+model, func(ctx context.Context) (int, error) {
		under, err := b.profileModel(ctx, model)
		if err != nil {
			if _, told := bedrockProfileTold.LoadOrStore(model, true); !told {
				Log("[bedrock] could not read which model %s runs, so it is planned at the %d-token window every Claude model has. Set the tier's context size, or allow bedrock:GetInferenceProfile: %v",
					model, anthropicDefaultContextSize, err)
			}
			return 0, err
		}
		Debug("[bedrock] %s runs %s", model, under)
		if w := claudeIDWindow(under); w > 0 {
			return w, nil
		}
		return anthropicDefaultContextSize, nil
	})
}

// bedrockProfileTold keeps the failed-lookup line to once per profile: the
// lookup is retried hourly, and a missing permission stays missing.
var bedrockProfileTold sync.Map

// profileModel is the id of the foundation model an inference profile runs
// ("anthropic.claude-sonnet-5-5-v1:0"). Asked by the profile's id, the ARN's
// last part, which needs no escaping in a path that is signed.
func (b *bedrockControl) profileModel(ctx context.Context, profile string) (string, error) {
	id := profile[strings.LastIndex(profile, "/")+1:]
	var out bedrockProfileSummary
	if err := getModelList(ctx, "bedrock", b.host()+"/inference-profiles/"+url.PathEscape(id), b.sign, &out); err != nil {
		return "", err
	}
	if under := out.model(); under != "" {
		return under, nil
	}
	return "", Error("Bedrock named no model for the profile")
}

// bedrockARNRegion pulls the region out of an AWS resource ARN in an error
// message, or "" when there is none to find.
//
// Worth reading rather than reporting the configured value beside it: the ARN
// is what the call ACTUALLY used, and the whole class of confusion here is a
// configured region that never reached the process.
func bedrockARNRegion(msg string) string {
	i := strings.Index(msg, "arn:aws:bedrock:")
	if i < 0 {
		return ""
	}
	rest := msg[i+len("arn:aws:bedrock:"):]
	j := strings.IndexByte(rest, ':')
	if j <= 0 {
		return ""
	}
	region := rest[:j]
	// A region is letters, digits and hyphens. Anything else means the ARN was
	// not shaped the way this assumes, and a wrong guess printed as fact is
	// worse than leaving it out.
	for _, c := range region {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return ""
		}
	}
	return region
}

// endSentence closes a sentence that does not close itself, so a caller can
// append to it without guessing.
//
// A provider message may or may not end in punctuation - AWS's IAM refusals do
// not, its validation errors do - and a caller that hardcoded "." produced
// "us-east-1.." on every Bedrock refusal carrying a hint.
func endSentence(s string) string {
	s = strings.TrimRight(s, " ")
	if s == "" {
		return s
	}
	switch s[len(s)-1] {
	case '.', '!', '?', ':', ';':
		return s
	}
	return s + "."
}

// withBedrockHint appends the hint for this message, if there is one.
func withBedrockHint(model, msg string) string {
	if h := bedrockHint(model, msg); h != "" {
		return endSentence(msg) + " " + h
	}
	return msg
}

// bedrockRegionNote says which region is in play and WHERE it came from.
//
// "It keeps using us-east-1 even though I set us-west-2" is the report this
// exists for, and it has two causes that look identical from outside: the
// region is set on the Worker LLM and not the Lead one (separate settings,
// separate stores), or $AWS_REGION on the service is answering instead. Both
// end at the same default, and nothing said so.
func bedrockRegionNote(configured, resolved, endpoint string) string {
	switch {
	case strings.TrimSpace(endpoint) != "":
		// An Endpoint wins over the region-derived host outright, and nothing
		// on screen shows it: the AWS region box goes on displaying whatever
		// it was set to while every call goes somewhere else. It is the one
		// cause of "I set us-west-2 and it still goes to us-east-1" that
		// cannot be found by looking at the region setting.
		return fmt.Sprintf("the AWS region setting (%s) is NOT deciding this - an Endpoint is set, and it wins over the region", chFirstRegion(configured, resolved))
	case configured != "":
		return fmt.Sprintf("region=%s (from this tier's AWS region setting)", resolved)
	case resolved == bedrockDefaultRegion:
		return fmt.Sprintf("region=%s (the default: neither this tier's AWS region setting nor $AWS_REGION named one)", resolved)
	default:
		return fmt.Sprintf("region=%s (from $AWS_REGION in the service environment, not the AWS region setting)", resolved)
	}
}

// chFirstRegion names the region setting in the words the reader set it in,
// falling back to what it resolved to.
func chFirstRegion(configured, resolved string) string {
	if configured != "" {
		return configured
	}
	return resolved
}

// ---- the aws_sigv4 credential --------------------------------------------
//
// An aws_sigv4 credential: each request it carries is signed with AWS
// Signature Version 4 as the governed dispatch sends it, so a service
// connector or an agent's tool reaches an AWS API (Bedrock, Polly, Titan)
// through the same allow list, audit and Private mode as any other key.
//
// The key is a stored access key pair, or this machine's own AWS identity
// (its profile, SSO session or environment, resolved and refreshed as the
// Bedrock tier always did). The machine's identity is the deployment's, so
// only a global credential, which an administrator makes, may sign with it:
// a person's own credential signing as the machine would borrow whatever the
// machine's AWS role may do.

// awsMachineSecret is what stands in the store for a credential that signs
// with the machine's identity, which is never stored.
const awsMachineSecret = "(machine)"

// checkAWSCredential refuses an aws_sigv4 credential that cannot sign: the
// machine's identity on a person's credential, or a key pair that is not
// one.
func checkAWSCredential(c SecureCredential, secret string) error {
	if c.AWSMachine {
		if c.Owner != "" || c.IsPerUser() {
			return fmt.Errorf("the machine's AWS identity is the deployment's: only a global credential, made by an administrator, may sign with it. Give this one an access key pair instead")
		}
		return nil
	}
	if s := strings.TrimSpace(secret); s != "" {
		if _, err := awsKeyPair(s); err != nil {
			return err
		}
	}
	return nil
}

// awsKeyPair reads a stored key pair, "ACCESS_KEY_ID:SECRET_ACCESS_KEY".
func awsKeyPair(secret string) (awsCreds, error) {
	id, key, ok := strings.Cut(strings.TrimSpace(secret), ":")
	id, key = strings.TrimSpace(id), strings.TrimSpace(key)
	if !ok || id == "" || key == "" || strings.Contains(key, ":") {
		return awsCreds{}, fmt.Errorf("an AWS key is ACCESS_KEY_ID:SECRET_ACCESS_KEY, the two joined by a colon")
	}
	return awsCreds{AccessKey: id, SecretKey: key, Source: "the credential's key pair"}, nil
}

// machineAWS keeps the machine's resolved AWS credentials per profile, each
// refreshed shortly before it expires.
var machineAWS = struct {
	sync.Mutex
	by map[string]*bedrockCreds
}{by: map[string]*bedrockCreds{}}

// machineAWSCreds is the machine's AWS identity under profile ("" is the
// usual chain: environment, the CLI, the credentials file).
func machineAWSCreds(profile string) (awsCreds, error) {
	machineAWS.Lock()
	c, ok := machineAWS.by[profile]
	if !ok {
		c = &bedrockCreds{profile: bedrockProfile(profile), explicit: profile != ""}
		machineAWS.by[profile] = c
	}
	machineAWS.Unlock()
	return c.get()
}

// awsCredsOf is the AWS credentials credential c signs with, from the
// machine or its stored key pair.
func awsCredsOf(c SecureCredential, secret string) (awsCreds, error) {
	if c.AWSMachine {
		// Refused here too, whatever path wrote the record: a person's
		// credential never signs as the machine.
		if c.Owner != "" || c.IsPerUser() {
			return awsCreds{}, fmt.Errorf("a person's credential does not sign as the machine")
		}
		return machineAWSCreds(strings.TrimSpace(c.AWSProfile))
	}
	return awsKeyPair(secret)
}

// awsScope is the region and service credential c signs for at host: its
// own, or read from an AWS address (service.region.amazonaws.com, or
// service.region.api.aws). A runtime host signs as its service
// (bedrock-runtime as bedrock).
func awsScope(c SecureCredential, host string) (region, service string, err error) {
	region, service = strings.TrimSpace(c.AWSRegion), strings.TrimSpace(c.AWSService)
	if region != "" && service != "" {
		return region, service, nil
	}
	h := strings.ToLower(host)
	if i := strings.LastIndex(h, ":"); i > 0 {
		h = h[:i]
	}
	var labels []string
	switch {
	case strings.HasSuffix(h, ".amazonaws.com"):
		labels = strings.Split(strings.TrimSuffix(h, ".amazonaws.com"), ".")
	case strings.HasSuffix(h, ".api.aws"):
		labels = strings.Split(strings.TrimSuffix(h, ".api.aws"), ".")
	}
	if len(labels) >= 2 {
		svc, reg := labels[len(labels)-2], labels[len(labels)-1]
		if alias, ok := awsSigningNames[svc]; ok {
			svc = alias
		}
		if region == "" {
			region = reg
		}
		if service == "" {
			service = svc
		}
	}
	if region == "" || service == "" {
		return "", "", fmt.Errorf("credential %q signs for AWS, and %s does not say which service and region: set them on the credential", c.Name, host)
	}
	return region, service, nil
}

// awsSigningNames are the hosts that sign as another service's name.
var awsSigningNames = map[string]string{"bedrock-runtime": "bedrock", "bedrock-agent-runtime": "bedrock"}

// signAWS signs the request with the credential, over the exact body it
// sends. A body streamed as it is read (an upload) cannot be hashed first,
// and is refused.
func (ac *apiCall) signAWS() bool {
	creds, err := awsCredsOf(ac.c, ac.secret)
	if err != nil {
		return ac.exit("", fmt.Errorf("credential %q: %w", ac.c.Name, err))
	}
	region, service, err := awsScope(ac.c, ac.req.URL.Host)
	if err != nil {
		return ac.exit("", err)
	}
	payload, err := requestPayload(ac.req)
	if err != nil {
		return ac.exit("", fmt.Errorf("credential %q signs for AWS: %w", ac.c.Name, err))
	}
	ac.awsSecrets = []string{creds.AccessKey, creds.SecretKey, creds.Session}
	if err := signAWSV4(ac.req, payload, creds, region, service, time.Now().UTC()); err != nil {
		return ac.exit("", fmt.Errorf("credential %q: %w", ac.c.Name, err))
	}
	return true
}

// requestPayload is the body req will send, read without spending it.
func requestPayload(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}
	if req.GetBody == nil {
		return nil, fmt.Errorf("an AWS signature covers the whole body, and this one is streamed as it is read")
	}
	rc, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// ---- billing each person separately --------------------------------------
//
// AWS splits a Bedrock bill by who made each call: when the caller is a role
// session carrying a session tag, the tag can be activated as a
// cost-allocation tag and Cost Explorer groups by it. AWS's own pattern for a
// shared role is the one here: assume the role once per person with the tag,
// keep the session for its hour, sign that person's calls with it. It covers
// every Bedrock API gohort speaks and every model, with nothing created per
// person in AWS. The design and its sources: docs/design/bedrock-billing-profiles.md.
//
// Who a call is for is costledger's Spender, the same person gohort's own
// ledger charges, so the AWS bill and the Cost page agree. Only model calls
// are signed as the session; the control-plane lookups keep the tier's own
// credentials.
//
// A session that cannot be had (trust policy changed, role gone, STS
// unreachable) never stops the call: it is signed with the tier's own
// credentials as before, counted as untagged for that person, and the assume
// is not tried again for billRetryAfter, so a broken role costs one STS call
// a minute per person rather than one per model call.

const (
	billDefaultKey    = "gohort-person"
	billDefaultShared = "shared"
	// billSessionSeconds is the session asked for: an hour, the most a role
	// chained from another role's session may have, and the least any role
	// allows as its maximum.
	billSessionSeconds = 3600
	billRetryAfter     = time.Minute
)

// bedrockBilling signs each model call as a tagged session of one role.
type bedrockBilling struct {
	role, key, shared, region string
	base                      *bedrockCreds

	mu       sync.Mutex
	sessions map[string]*billSession // by tag value
}

// billSession is one tag value's session of the role, or why there is none.
type billSession struct {
	mu       sync.Mutex
	cur      awsCreds
	expires  time.Time
	failedAt time.Time
	failure  string
}

// billing is a's bedrockBilling over the tier's own credentials base, nil when
// billing by person is off or cannot apply. A Bedrock API key cannot be
// tagged: it is not a role session, so the setting is said once and ignored.
func (a bedrockAuth) billing(base *bedrockCreds, region string) *bedrockBilling {
	role := strings.TrimSpace(a.billRole)
	if role == "" {
		return nil
	}
	if a.bearer != "" || base == nil {
		Log("[bedrock] billing each person separately needs AWS credentials; this tier signs with a Bedrock API key, so its calls are not tagged")
		return nil
	}
	key := strings.TrimSpace(a.billKey)
	if key == "" {
		key = billDefaultKey
	}
	shared := strings.TrimSpace(a.billShared)
	if shared == "" {
		shared = billDefaultShared
	}
	return &bedrockBilling{role: role, key: key, shared: shared, region: region, base: base,
		sessions: map[string]*billSession{}}
}

// callCreds is what a model call under ctx signs with: the tagged session of
// the person it is for when b bills by person, else the tier's own
// credentials. A nil b is billing off.
func (b *bedrockBilling) callCreds(ctx context.Context, base *bedrockCreds) (awsCreds, error) {
	if b == nil {
		return base.get()
	}
	person := costledger.SpenderFrom(ctx).Person
	value := b.value(person)
	if value == "" {
		return base.get()
	}
	c, err := b.session(value).get(ctx, b, value)
	if err == nil {
		return c, nil
	}
	billNoteUntagged(person, value, err)
	return base.get()
}

// value is the tag person's calls carry: their Billing tag, else their
// username, else b's shared value for work with no person behind it; cleaned
// to what AWS takes in a tag value.
func (b *bedrockBilling) value(person string) string {
	v := b.shared
	if person != "" {
		v = person
		if t := costledger.BillingTag(person); t != "" {
			v = t
		}
	}
	return billTagValue(v)
}

func (b *bedrockBilling) session(value string) *billSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[value]
	if s == nil {
		s = &billSession{}
		b.sessions[value] = s
	}
	return s
}

// get is s's credentials, assuming the role again when they are near expiry.
// One caller assumes while others for the same value wait, so a burst of
// calls for one person makes one STS call.
func (s *billSession) get(ctx context.Context, b *bedrockBilling, value string) (awsCreds, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.cur.AccessKey != "" && now.Before(s.expires.Add(-credRefreshMargin)) {
		return s.cur, nil
	}
	if !s.failedAt.IsZero() && now.Sub(s.failedAt) < billRetryAfter {
		return awsCreds{}, Error(s.failure)
	}
	base, err := b.base.get()
	if err == nil {
		var c awsCreds
		var exp time.Time
		c, exp, err = assumeRoleTagged(ctx, base, b.region, b.role, billSessionName(value), b.key, value)
		if err == nil {
			s.cur, s.expires, s.failedAt, s.failure = c, exp, time.Time{}, ""
			return c, nil
		}
	}
	s.cur, s.failedAt, s.failure = awsCreds{}, now, err.Error()
	Log("[bedrock] could not bill %s=%s separately, so its calls go untagged for now: %v", b.key, value, err)
	return awsCreds{}, err
}

// billUntagged counts, per person, the model calls that went out untagged
// because their session could not be had, and the last reason. The Cost
// page's tagged-against-untagged split reads it.
var billUntagged = struct {
	sync.Mutex
	m map[string]*billUntaggedCount
}{m: map[string]*billUntaggedCount{}}

type billUntaggedCount struct {
	Calls  int
	Reason string
	Last   time.Time
}

func billNoteUntagged(person, value string, err error) {
	if person == "" {
		person = "(" + value + ")"
	}
	billUntagged.Lock()
	defer billUntagged.Unlock()
	n := billUntagged.m[person]
	if n == nil {
		n = &billUntaggedCount{}
		billUntagged.m[person] = n
	}
	n.Calls++
	n.Reason = err.Error()
	n.Last = time.Now()
}

// billTagValue is v as AWS takes it in a tag value: letters, digits, spaces
// and _ . : / = + - @, at most 256 characters. Anything else becomes "-".
func billTagValue(v string) string {
	v = strings.TrimSpace(v)
	var b strings.Builder
	n := 0
	for _, r := range v {
		if n == 256 {
			break
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) || strings.ContainsRune("_.:/=+-@", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		n++
	}
	return b.String()
}

// billSessionName is the session's name for value, which CloudTrail and the
// invocation logs show as part of the caller: "gohort-" and value in what AWS
// takes there (ASCII letters, digits and _ + = , . @ -), 2 to 64 characters.
func billSessionName(value string) string {
	var b strings.Builder
	b.WriteString("gohort-")
	for _, r := range value {
		if b.Len() == 64 {
			break
		}
		if r < 128 && (r == '_' || r == '+' || r == '=' || r == ',' || r == '.' || r == '@' || r == '-' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// stsEndpoint is the STS address for region, a variable so a test can stand
// in for STS.
var stsEndpoint = func(region string) string { return "https://sts." + region + ".amazonaws.com/" }

// stsAssumeRoleReply and stsErrorReply are the parts of STS's XML replies
// read here.
type stsAssumeRoleReply struct {
	Result struct {
		Credentials struct {
			AccessKeyID     string `xml:"AccessKeyId"`
			SecretAccessKey string `xml:"SecretAccessKey"`
			SessionToken    string `xml:"SessionToken"`
			Expiration      string `xml:"Expiration"`
		} `xml:"Credentials"`
	} `xml:"AssumeRoleResult"`
}

type stsErrorReply struct {
	Error struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

// assumeRoleTagged takes on role as session, tagged key=value, signing with
// base, and returns the session's credentials and when they expire. It runs
// on its own clock: a model call cancelled while its person's session is
// being had must not mark the role as failing for everyone after it.
func assumeRoleTagged(ctx context.Context, base awsCreds, region, role, session, key, value string) (awsCreds, time.Time, error) {
	form := url.Values{}
	form.Set("Action", "AssumeRole")
	form.Set("Version", "2011-06-15")
	form.Set("RoleArn", role)
	form.Set("RoleSessionName", session)
	form.Set("DurationSeconds", strconv.Itoa(billSessionSeconds))
	form.Set("Tags.member.1.Key", key)
	form.Set("Tags.member.1.Value", value)
	body := []byte(form.Encode())

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stsEndpoint(region), bytes.NewReader(body))
	if err != nil {
		return awsCreds{}, time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	if err := signAWSV4(req, body, base, region, "sts", time.Now().UTC()); err != nil {
		return awsCreds{}, time.Time{}, err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return awsCreds{}, time.Time{}, fmt.Errorf("could not reach STS: %w", err)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return awsCreds{}, time.Time{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var e stsErrorReply
		if xml.Unmarshal(reply, &e) == nil && e.Error.Code != "" {
			return awsCreds{}, time.Time{}, fmt.Errorf("STS refused to let this machine take on %s tagged %s: %s: %s", role, key, e.Error.Code, e.Error.Message)
		}
		return awsCreds{}, time.Time{}, fmt.Errorf("STS answered %d to taking on %s", resp.StatusCode, role)
	}
	var r stsAssumeRoleReply
	if err := xml.Unmarshal(reply, &r); err != nil {
		return awsCreds{}, time.Time{}, fmt.Errorf("STS answered something other than credentials: %w", err)
	}
	c := r.Result.Credentials
	if c.AccessKeyID == "" || c.SecretAccessKey == "" || c.SessionToken == "" {
		return awsCreds{}, time.Time{}, Error("STS answered without credentials")
	}
	exp, err := time.Parse(time.RFC3339, c.Expiration)
	if err != nil {
		exp = time.Now().Add(billSessionSeconds * time.Second)
	}
	return awsCreds{AccessKey: c.AccessKeyID, SecretKey: c.SecretAccessKey, Session: c.SessionToken,
		Source: "role " + role + " as " + session}, exp, nil
}

// BillingCheck takes on cfg's billing role for person's calls, as a model
// call for them would, and says what their calls are tagged with: "" when
// cfg does not bill each person separately, an error saying why their calls
// would go out untagged. For the tier's Test, which shows the result before
// anyone relies on the bill.
func (cfg LLMProviderConfig) BillingCheck(ctx context.Context, person string) (string, error) {
	auth := cfg.bedrockAuth()
	if !strings.EqualFold(strings.TrimSpace(cfg.Provider), "bedrock") || strings.TrimSpace(auth.billRole) == "" {
		return "", nil
	}
	if auth.bearer != "" {
		return "", Error("billing each person separately needs AWS credentials, and this tier signs with a Bedrock API key, which cannot be tagged")
	}
	base, err := auth.creds()
	if err != nil {
		return "", err
	}
	b := auth.billing(base, bedrockRegion(cfg.Region))
	creds, err := base.get()
	if err != nil {
		return "", err
	}
	value := b.value(person)
	if _, _, err := assumeRoleTagged(ctx, creds, b.region, b.role, billSessionName(value), b.key, value); err != nil {
		return "", err
	}
	who := "work with no one behind it"
	if person != "" {
		who = person + "'s calls"
	}
	return fmt.Sprintf("%s are tagged %s=%s", who, b.key, value), nil
}
