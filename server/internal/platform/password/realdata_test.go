package password

// A proof on a copy of a real database: the dev seed users, whose hashes Orbit 0.5.1 wrote, verify with the
// dev password. Set ORBIT_PROOF_DB to an SQLite copy of a dev database; the test skips without it.

import (
	"database/sql"
	"os"
	"testing"

	_ "modernc.org/sqlite"
)

func TestVerifiesTheDevUsersOfARustDatabase(t *testing.T) {
	path := os.Getenv("ORBIT_PROOF_DB")
	if path == "" {
		t.Skip("set ORBIT_PROOF_DB")
	}
	database, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	rows, err := database.Query("SELECT email, password_hash FROM users " +
		"WHERE email IN ('test@example.com', 'member@example.com') AND password_hash LIKE '$argon2%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	s, checked := NewService(), 0
	for rows.Next() {
		var email, hash string
		if err := rows.Scan(&email, &hash); err != nil {
			t.Fatal(err)
		}
		got, err := s.Verify("password", hash)
		if err != nil || !got.Valid {
			t.Errorf("%s: %+v, %v", email, got, err)
		}
		if wrong, _ := s.Verify("passwort", hash); wrong.Valid {
			t.Errorf("%s: a wrong password verified", email)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no dev seed user with a password in the database")
	}
	t.Logf("verified %d dev users' Rust argon2 hashes", checked)
}
