package domain

import "testing"

func TestCheckFailureText(t *testing.T) {
	for _, tc := range []struct {
		failure CheckFailure
		want    string
	}{
		{CheckFailure{}, ""},
		{CheckFailure{Class: "token=secret"}, ""},
		{CheckFailure{Class: FailureTimeout}, "timed out"},
		{CheckFailure{Class: FailureHTTPStatus, HTTPStatus: 303}, "unexpected HTTP status 303"},
		{CheckFailure{Class: FailureHTTPStatus}, "unexpected HTTP status"},
		{CheckFailure{Class: FailureHTTPStatus, HTTPStatus: 303, CrossHost: true}, "unexpected HTTP status 303, redirected to a different host"},
		{CheckFailure{Class: FailureKeyword, HTTPStatus: 200, CrossHost: true}, "keyword not found, redirected to a different host"},
		{CheckFailure{Class: FailureRedirect}, "redirect failed"},
		{CheckFailure{Class: FailureRedirect, CrossHost: true}, "cross-host redirect not allowed"},
	} {
		if got := tc.failure.Text(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.failure, got, tc.want)
		}
	}
}
