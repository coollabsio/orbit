package instance

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"sort"
)

const providerColumns = "SELECT provider, client_id, client_secret, issuer, display_name FROM sign_in_providers "

// savedProvider is a sign_in_providers row; false for an unknown provider or an OIDC row without a valid issuer.
func savedProvider(row interface{ Scan(...any) error }) (SavedSignInProvider, bool, error) {
	var (
		name, clientID      string
		secret              []byte
		issuer, displayName sql.NullString
	)
	if err := row.Scan(&name, &clientID, &secret, &issuer, &displayName); err != nil {
		return SavedSignInProvider{}, false, err
	}
	provider, ok := ParseProvider(name)
	if !ok {
		return SavedSignInProvider{}, false, nil
	}
	saved := SavedSignInProvider{Provider: provider, ClientID: clientID, ClientSecret: secret}
	if provider == OIDC {
		if !issuer.Valid || !displayName.Valid {
			return SavedSignInProvider{}, false, nil
		}
		parsed, err := url.Parse(issuer.String)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return SavedSignInProvider{}, false, nil
		}
		saved.OIDC = &OIDCSettings{Issuer: urlString(parsed), DisplayName: displayName.String}
	}
	return saved, true, nil
}

// urlString is the url crate's serialization of a parsed URL: an empty path becomes "/".
func urlString(u *url.URL) string {
	if u.Path == "" && u.Opaque == "" {
		u.Path = "/"
	}
	return u.String()
}

// SignInProviders are the environment's providers and the saved ones the environment does not replace, sorted
// by name.
func (s *Store) SignInProviders(ctx context.Context) ([]SavedSignInProvider, error) {
	rows, err := s.db.Pool().QueryContext(ctx, providerColumns+"ORDER BY provider")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	env := EnvironmentOf(s.db)
	providers := append([]SavedSignInProvider{}, env.SignInProviders...)
	for rows.Next() {
		saved, ok, err := savedProvider(rows)
		if err != nil {
			return nil, err
		}
		if ok && env.SignInProvider(saved.Provider) == nil {
			providers = append(providers, saved)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(providers, func(i, j int) bool { return providers[i].Provider < providers[j].Provider })
	return providers, nil
}

// SignInProvider is the environment's provider, else the saved one; nil when neither.
func (s *Store) SignInProvider(ctx context.Context, p Provider) (*SavedSignInProvider, error) {
	if saved := EnvironmentOf(s.db).SignInProvider(p); saved != nil {
		copy := *saved
		return &copy, nil
	}
	saved, ok, err := savedProvider(s.db.Pool().QueryRowContext(ctx, providerColumns+"WHERE provider = $1", string(p)))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !ok) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &saved, nil
}
