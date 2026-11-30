type auditOSS001ReviewerAuth struct {
	cookie *http.Cookie
}

func auditOSS001ReviewerHTTP(t *testing.T, f auditFixGRFixture, method, path string, body any, bearer string, cookie *http.Cookie) (int, []byte, []*http.Cookie) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal("could not encode isolated reviewer request")
	}
	request, err := http.NewRequestWithContext(f.ctx, method, f.origin.URL+path, bytes.NewReader(encoded))
	if err != nil {
		t.Fatal("could not create isolated reviewer request")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", f.server.cfg.FrontendOrigin)
	if cookie != nil {
		request.AddCookie(cookie)
	} else if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := f.origin.Client().Do(request)
	if err != nil {
		t.Fatalf("isolated reviewer request failed for %s %s", method, path)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		t.Fatal("could not read isolated reviewer response")
	}
	return response.StatusCode, raw, response.Cookies()
}

func (auth *auditOSS001ReviewerAuth) approve(t *testing.T, f auditFixGRFixture, path string, body any) map[string]any {
	t.Helper()
	reviewerID := f.userIDs[f.reviewer]
	var publicID string
	if err := f.db.QueryRow(f.ctx, "select public_id from users where id=$1", reviewerID).Scan(&publicID); err != nil {
		t.Fatal("could not identify the original isolated reviewer")
	}
	const mePath = "/api/v1/auth/me"
	prior, raw, _ := auditOSS001ReviewerHTTP(t, f, http.MethodGet, mePath, nil, f.reviewer, auth.cookie)
	receipt := map[string]any{"priorAuthHTTP": prior, "reauthenticated": false, "sameReviewer": true}
	if prior == http.StatusUnauthorized && auth.cookie == nil {
		var problem struct{ Error string }
		if err := json.Unmarshal(raw, &problem); err != nil || problem.Error != "authentication session has expired" {
			t.Fatal("the old reviewer did not return the expected expired-session response")
		}

		// Provision the original synthetic reviewer's previously unset
		// password after the expired credential has been rejected. This
		// changes no permission, account identity or creator quota.
		password := "MCMods-reviewer-" + randomCatalogPublicID() + randomCatalogPublicID() + "!"
		hash, err := security.HashPassword(password)
		if err != nil {
			t.Fatal("could not hash isolated reviewer password")
		}
		var username string
		err = f.db.QueryRow(f.ctx, "update users set password_hash=$2 where id=$1 and password_hash='not-used' returning username", reviewerID, hash).Scan(&username)
		if err != nil {
			t.Fatal("could not provision the same isolated reviewer")
		}
		login, _, cookies := auditOSS001ReviewerHTTP(t, f, http.MethodPost, "/api/v1/auth/login", loginRequest{Account: username, Password: password}, "", nil)
		if login != http.StatusOK {
			t.Fatalf("isolated reviewer login failed with HTTP %d", login)
		}
		for _, cookie := range cookies {
			if cookie.Name == authSessionCookieName && cookie.HttpOnly && cookie.Value != "" {
				auth.cookie = cookie
			}
		}
		if auth.cookie == nil {
			t.Fatal("isolated reviewer login did not issue an HttpOnly session")
		}
		confirmed, reader, _ := auditOSS001ReviewerHTTP(t, f, http.MethodGet, mePath, nil, "", auth.cookie)
		raw = reader
		receipt["loginHTTP"] = login
		receipt["reauthenticated"] = true
		receipt["verifiedAuthHTTP"] = confirmed
		if confirmed != http.StatusOK {
			t.Fatalf("renewed isolated reviewer authentication failed with HTTP %d", confirmed)
		}
	} else if prior != http.StatusOK {
		t.Fatalf("isolated reviewer preflight failed with HTTP %d", prior)
	}
	actor := decodeTEST022Data[struct{ ID string }](t, raw)
	if publicID == "" || actor.ID != publicID {
		t.Fatal("reviewer authentication changed the isolated reviewer identity")
	}
	approved, _, _ := auditOSS001ReviewerHTTP(t, f, http.MethodPatch, path, body, f.reviewer, auth.cookie)
	if approved != http.StatusOK {
		t.Fatalf("isolated reviewer approval failed with HTTP %d", approved)
	}
	receipt["approvalHTTP"] = approved
	return receipt
}

func auditOSS001ExpiredReviewerFixture(t *testing.T, f *auditFixGRFixture) {
	t.Helper()
	// This short, isolated regression supplies only a stale test credential for
	// rejection. Accepted sessions still come from the real login endpoint.
	claims, err := security.ParseToken(f.server.cfg.JWTSecret, f.reviewer)
	if err != nil {
		t.Fatal("could not inspect the isolated reviewer test credential")
	}
	claims.IssuedAt = time.Now().Add(-2 * time.Hour).Unix()
	claims.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	expired, err := security.SignToken(f.server.cfg.JWTSecret, claims)
	if err != nil {
		t.Fatal("could not make the expired reviewer fixture")
	}
	f.userIDs[expired] = f.userIDs[f.reviewer]
	f.reviewer = expired
}
