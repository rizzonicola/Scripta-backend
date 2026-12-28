package auth

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Validate è fail-closed: senza exp o senza jti la sessione è rifiutata
// anche se firma, subject e credential sono corretti.
func TestAdminSessionValidateRequiresExpAndJTI(t *testing.T) {
	m := NewAdminSessionManager("segreto-di-test", "password-admin", time.Hour)
	sign := func(claims adminSessionClaims) string {
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	base := func() adminSessionClaims {
		return adminSessionClaims{
			RegisteredClaims: jwt.RegisteredClaims{
				ID:        "jti-1",
				Subject:   adminSessionSubject,
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
				IssuedAt:  jwt.NewNumericDate(time.Now()),
			},
			Credential: m.credential,
		}
	}
	if err := m.Validate(context.Background(), sign(base())); err != nil {
		t.Fatalf("sessione completa rifiutata: %v", err)
	}
	noExp := base()
	noExp.ExpiresAt = nil
	if err := m.Validate(context.Background(), sign(noExp)); err == nil {
		t.Fatal("sessione senza exp accettata")
	}
	noJTI := base()
	noJTI.ID = ""
	if err := m.Validate(context.Background(), sign(noJTI)); err == nil {
		t.Fatal("sessione senza jti accettata")
	}
}
