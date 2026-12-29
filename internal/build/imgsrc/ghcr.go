package imgsrc

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	dockerauth "github.com/containerd/containerd/v2/core/remotes/docker/auth"
	remoteserrors "github.com/containerd/containerd/v2/core/remotes/errors"
	"github.com/docker/docker-credential-helpers/credentials"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/moby/buildkit/session/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const ghcrHost = "ghcr.io"

var ghcrPullScope = regexp.MustCompile(`^repository:[a-z0-9._-]+(/[a-z0-9._-]+)+:pull$`)

func (ap *buildkitAuthProvider) FetchToken(ctx context.Context, req *auth.FetchTokenRequest) (*auth.FetchTokenResponse, error) {
	if ap.ghcrClient == nil || req.Host != ghcrHost {
		return nil, status.Error(codes.Unavailable, "client side tokens disabled")
	}
	// The builder supplies the challenge. Pin the destination and permissions
	// before consulting Docker, and never follow a redirect with the login.
	if req.Realm != "https://ghcr.io/token" || req.Service != ghcrHost || len(req.Scopes) == 0 {
		return nil, errors.New("unexpected GHCR token challenge")
	}
	for _, scope := range req.Scopes {
		if !ghcrPullScope.MatchString(scope) {
			return nil, errors.New("only GHCR repository pull scopes are allowed")
		}
	}

	login, err := ghcrLogin(ctx)
	if err != nil {
		return nil, err
	}
	token, err := dockerauth.FetchToken(ctx, ap.ghcrClient, nil, dockerauth.TokenOptions{
		Realm:    req.Realm,
		Service:  req.Service,
		Scopes:   req.Scopes,
		Username: login.Username,
		Secret:   login.Password,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var refusal remoteserrors.ErrUnexpectedStatus
		if errors.As(err, &refusal) {
			return nil, fmt.Errorf("GHCR pull token request failed (HTTP %d)", refusal.StatusCode)
		}

		return nil, errors.New("could not fetch GHCR pull token")
	}
	if tokenDelegatesSecret(token.Token, login.Password) {
		return nil, errors.New("GHCR returned the Docker login instead of a scoped pull token")
	}
	resp := &auth.FetchTokenResponse{Token: token.Token, ExpiresIn: int64(token.ExpiresInSeconds)}
	if !token.IssuedAt.IsZero() {
		resp.IssuedAt = token.IssuedAt.Unix()
	}

	return resp, nil
}

func tokenDelegatesSecret(token, secret string) bool {
	if secret == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1 {
		return true
	}
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		decoded, err := encoding.DecodeString(token)
		if err == nil && subtle.ConstantTimeCompare(decoded, []byte(secret)) == 1 {
			return true
		}
	}

	return false
}

func ghcrLogin(ctx context.Context) (authn.AuthConfig, error) {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return authn.AuthConfig{}, errors.New("could not locate Docker config")
		}
		dir = filepath.Join(home, ".docker")
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return authn.AuthConfig{}, nil
	}
	// Decode only the selected entry. Docker's full config loader decodes all
	// logins and its native store forwards helper stderr to the terminal.
	var cfg struct {
		Auths       map[string]json.RawMessage `json:"auths"`
		CredHelpers map[string]string          `json:"credHelpers"`
		CredsStore  string                     `json:"credsStore"`
	}
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return authn.AuthConfig{}, errors.New("could not read Docker config for GHCR")
	}
	helper, configured := cfg.CredHelpers[ghcrHost]
	if !configured {
		helper = cfg.CredsStore
	}
	if helper != "" {
		return ghcrHelperLogin(ctx, helper)
	}
	var login authn.AuthConfig
	if entry := cfg.Auths[ghcrHost]; entry != nil {
		if json.Unmarshal(entry, &login) != nil {
			return authn.AuthConfig{}, errors.New("invalid GHCR login in Docker config")
		}
		if (login.Username == "") != (login.Password == "") || login.IdentityToken != "" || login.RegistryToken != "" {
			return authn.AuthConfig{}, errors.New("expected a Docker username and password for GHCR")
		}
	}

	return login, nil
}

func ghcrHelperLogin(ctx context.Context, helper string) (authn.AuthConfig, error) {
	if strings.ContainsAny(helper, `/\`) {
		return authn.AuthConfig{}, errors.New("invalid Docker credential helper name")
	}
	cmd := exec.CommandContext(ctx, "docker-credential-"+helper, "get") // #nosec G204 -- local Docker configuration selects the helper
	cmd.Stdin = strings.NewReader(ghcrHost)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return authn.AuthConfig{}, ctx.Err()
		}
		if credentials.IsErrCredentialsNotFoundMessage(string(out)) {
			return authn.AuthConfig{}, nil
		}

		return authn.AuthConfig{}, errors.New("could not read GHCR login from Docker credential helper")
	}
	var cred credentials.Credentials
	if json.Unmarshal(out, &cred) != nil || (cred.ServerURL != "" && cred.ServerURL != ghcrHost) ||
		cred.Username == "" || cred.Username == "<token>" || cred.Secret == "" {
		return authn.AuthConfig{}, errors.New("invalid GHCR login from Docker credential helper")
	}

	return authn.AuthConfig{Username: cred.Username, Password: cred.Secret}, nil
}
