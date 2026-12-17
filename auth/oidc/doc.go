// Package oidc makes a service that signs people in with the auth kit an OpenID
// provider: "sign in with our account" for other programs.
//
//	op, err := oidc.New(db, sessions, oidc.Users{Tokens: ..., UserInfo: ...})
//	err = op.Migrate()
//	op.Mount(router) // at the root of the issuer
//
// The kit has the protocol: endpoints, tokens and their storage. The service has
// the people and the pages: a sign-in page that calls Request and Approve, and,
// for programs without a browser, a page that calls Device and ApproveDevice.
//
// Every approval creates a session in the auth.SessionStore, and the grant has
// that session's ID. auth.Kit.RevokeUser and Kit.Revoke therefore end what other
// programs got too.
//
// See README.md for the integration and for what the service must do itself.
package oidc
