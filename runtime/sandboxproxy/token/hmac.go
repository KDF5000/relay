package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
)

// Claims is the stateless payload signed by steer-server and verified by steer-proxy.
type Claims struct {
	OpenID          string `json:"open_id"`
	Username        string `json:"username,omitempty"`
	BytedCLIProfile string `json:"bytedcli_profile,omitempty"`
	LarkHome        string `json:"lark_home,omitempty"`
	KRB5CCName      string `json:"krb5ccname,omitempty"`
	AllowedTaskDir  string `json:"allowed_task_dir,omitempty"`
	RunID           string `json:"run_id,omitempty"`
	Exp             int64  `json:"exp"`
}

func (c Claims) Principal() config.Principal {
	return config.Principal{
		OpenID:          c.OpenID,
		Username:        c.Username,
		BytedCLIProfile: c.BytedCLIProfile,
		LarkHome:        c.LarkHome,
		KRB5CCName:      c.KRB5CCName,
		AllowedTaskDir:  c.AllowedTaskDir,
	}
}

// Sign encodes claims as `<base64url(json)>.<base64url(hmac-sha256)>`.
func Sign(secret string, claims Claims) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("hmac secret is required")
	}
	if claims.OpenID == "" {
		return "", errors.New("open_id is required")
	}
	if claims.Exp == 0 {
		claims.Exp = time.Now().Add(2 * time.Hour).Unix()
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

// Verify checks the HMAC signature and expiration timestamp.
func Verify(secret, rawToken string, now time.Time) (Claims, error) {
	if strings.TrimSpace(secret) == "" {
		return Claims{}, errors.New("hmac secret not configured")
	}
	payload, sigStr, ok := strings.Cut(rawToken, ".")
	if !ok || payload == "" || sigStr == "" {
		return Claims{}, errors.New("malformed token")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil {
		return Claims{}, errors.New("invalid token signature encoding")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, expectedSig) {
		return Claims{}, errors.New("invalid token signature")
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Claims{}, errors.New("invalid token payload encoding")
	}
	var claims Claims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return Claims{}, fmt.Errorf("invalid token payload: %w", err)
	}
	if claims.OpenID == "" {
		return Claims{}, errors.New("missing open_id in token")
	}
	if claims.Exp > 0 && now.Unix() > claims.Exp {
		return Claims{}, errors.New("token expired")
	}
	return claims, nil
}
