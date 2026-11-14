package auth

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/oauth2"
)

// profile is the claims a display name is taken from, in this order.
type profile struct {
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	Email             string `json:"email"`
}

// nameOf is what a signed-in reader is called: the ID token's name, else
// its preferred_username or email, else the subject.
//
// An ID token need not carry any of them. Some providers (Zitadel, unless
// the application has "User Info inside ID Token") keep profile claims for
// the userinfo endpoint, so when the ID token has no name the endpoint is
// asked once, with the access token of this sign-in. That is for display
// only: whatever goes wrong there, the sign-in succeeds, with what the ID
// token had.
func (a *Auth) nameOf(ctx context.Context, p *oidcProvider, token *oauth2.Token, subject string, claims profile) string {
	if strings.TrimSpace(claims.Name) == "" {
		info, err := a.userinfo(ctx, p, token, subject)
		if err != nil {
			a.log.WarnContext(ctx, "no display name from the userinfo endpoint: using what the ID token has",
				"subject", subject, "error", err.Error())
		}
		claims = profile{
			Name:              info.Name,
			PreferredUsername: firstSet(claims.PreferredUsername, info.PreferredUsername),
			Email:             firstSet(claims.Email, info.Email),
		}
	}
	return displayName(claims.Name, claims.PreferredUsername, claims.Email, subject)
}

func firstSet(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// userinfo asks the issuer's userinfo endpoint who the access token is for.
// The errors it returns never contain the token.
func (a *Auth) userinfo(ctx context.Context, p *oidcProvider, token *oauth2.Token, subject string) (profile, error) {
	if p.provider.UserInfoEndpoint() == "" {
		return profile{}, errors.New("the issuer names no userinfo endpoint")
	}
	// ctx carries the HTTP client, whose timeout bounds the call.
	info, err := p.provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil {
		// The library's error can quote the response body; the status
		// line is enough, and nothing of the request is repeated.
		return profile{}, errors.New("the userinfo request failed")
	}
	// OpenID Connect Core 5.3.2: a response for another subject must not
	// be used.
	if !equal(info.Subject, subject) {
		return profile{}, errors.New("the userinfo response is for another subject")
	}
	var out profile
	if err := info.Claims(&out); err != nil {
		return profile{}, errors.New("the userinfo claims do not parse")
	}
	return out, nil
}
