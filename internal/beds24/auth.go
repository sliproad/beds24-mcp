package beds24

import (
	"context"
	"errors"
	"net/http"
)

// How Beds24 authentication works, in the order a new connection uses it:
//
//  1. The account owner creates an INVITE CODE in the Beds24 control panel
//     and picks its permissions there. The code expires after 24 hours.
//  2. ExchangeInviteCode swaps the invite code for a REFRESH TOKEN (long
//     lived) and a first ACCESS TOKEN (24 hours).
//  3. Every data call carries the access token.
//  4. When the access token runs out, RefreshAccessToken gets a new one with
//     the refresh token. The refresh token itself stays the same.
//  5. DeleteRefreshToken ends the connection on Beds24's side.

// ExchangeInviteCode swaps a one-time invite code for a refresh token and a
// first access token.
//
// deviceName is a label Beds24 stores with the token, so the account owner
// can recognise this connection in their control panel.
func (c *Client) ExchangeInviteCode(ctx context.Context, inviteCode, deviceName string) (TokenSet, error) {
	var out TokenSet
	_, err := c.do(ctx, call{
		method:  http.MethodGet,
		path:    "/authentication/setup",
		headers: map[string]string{"code": inviteCode, "deviceName": deviceName},
	}, &out)
	if err != nil {
		return TokenSet{}, err
	}
	if out.RefreshToken == "" || out.Token == "" {
		return TokenSet{}, errors.New("beds24: the reply to the invite code contained no tokens")
	}
	return out, nil
}

// RefreshAccessToken uses a refresh token to get a new access token.
func (c *Client) RefreshAccessToken(ctx context.Context, refreshToken string) (AccessToken, error) {
	var out AccessToken
	_, err := c.do(ctx, call{
		method:  http.MethodGet,
		path:    "/authentication/token",
		headers: map[string]string{"refreshToken": refreshToken},
	}, &out)
	if err != nil {
		return AccessToken{}, err
	}
	if out.Token == "" {
		return AccessToken{}, errors.New("beds24: the reply to the refresh token contained no access token")
	}
	return out, nil
}

// TokenDetails asks Beds24 what an access token is allowed to do.
func (c *Client) TokenDetails(ctx context.Context, accessToken string) (TokenDetails, error) {
	var raw struct {
		ValidToken bool `json:"validToken"`
		Token      struct {
			OwnerID number   `json:"ownerId"`
			Scopes  []string `json:"scopes"`
		} `json:"token"`
	}
	_, err := c.do(ctx, call{
		method:  http.MethodGet,
		path:    "/authentication/details",
		headers: tokenHeader(accessToken),
	}, &raw)
	if err != nil {
		return TokenDetails{}, err
	}
	return TokenDetails{
		Valid:   raw.ValidToken,
		OwnerID: int64(raw.Token.OwnerID),
		Scopes:  raw.Token.Scopes,
	}, nil
}

// DeleteRefreshToken tells Beds24 to stop accepting a refresh token. After
// this the connection is gone on their side too.
func (c *Client) DeleteRefreshToken(ctx context.Context, refreshToken string) error {
	_, err := c.do(ctx, call{
		method:  http.MethodDelete,
		path:    "/authentication/token",
		headers: map[string]string{"refreshToken": refreshToken},
	}, nil)
	return err
}
