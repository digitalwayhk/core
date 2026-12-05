package safe

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/require"
)

func TestIssueTokenPairSeparatesAccessAndRefreshClaims(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := NewClaims("user-1", "用户一")
	claims.AddData("shop_level", "gold")

	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims:               claims,
		AuthType:             types.AuthTypeUser,
		IssuedAt:             now,
		AccessSecret:         "access-secret-for-test",
		AccessExpireSeconds:  7200,
		RefreshSecret:        "refresh-secret-for-test",
		RefreshExpireSeconds: 2592000,
		IssueRefresh:         true,
	})
	require.NoError(t, err)
	require.Equal(t, "Bearer", pair.TokenType)
	require.Equal(t, int64(7200), pair.AccessExpiresIn)
	require.Equal(t, int64(2592000), pair.RefreshExpiresIn)

	access := parseTokenClaims(t, pair.AccessToken, "access-secret-for-test")
	refresh := parseTokenClaims(t, pair.RefreshToken, "refresh-secret-for-test")
	require.Equal(t, "gold", access["shop_level"])
	require.NotContains(t, refresh, "shop_level")
	require.Equal(t, "access", access["token_use"])
	require.Equal(t, "refresh", refresh["token_use"])
	require.Equal(t, "auth", access["auth_type"])
	require.Equal(t, "auth", refresh["auth_type"])
	require.EqualValues(t, now.Unix(), access["iat"])
	require.EqualValues(t, now.Add(7200*time.Second).Unix(), access["exp"])
	require.EqualValues(t, now.Unix(), refresh["iat"])
	require.EqualValues(t, now.Add(2592000*time.Second).Unix(), refresh["exp"])
}

func TestIssueTokenPairEncryptsSecretClaimsWithAccessDomainSecret(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := NewClaims("user-1", "用户一")
	require.NoError(t, claims.ConfigureSecretData("access-secret", types.AuthTypeUser))
	require.NoError(t, claims.AddSecretData("api_key", "private-api-key"))

	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeUser, IssuedAt: now,
		AccessSecret: "access-secret", AccessExpireSeconds: 3600,
		RefreshSecret: "refresh-secret", RefreshExpireSeconds: 7200, IssueRefresh: true,
	})
	require.NoError(t, err)

	rawAccess := parseTokenClaims(t, pair.AccessToken, "access-secret")
	require.NotContains(t, string(mustJSON(t, rawAccess)), "private-api-key")
	require.Contains(t, rawAccess, "secret_args")
	require.NotContains(t, parseTokenClaims(t, pair.RefreshToken, "refresh-secret"), "secret_args")

	verified, err := ValidateAccessToken(pair.AccessToken, "access-secret", types.AuthTypeUser, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, "private-api-key", verified.SecretClaims["api_key"])
	require.NotContains(t, verified.Claims, "secret_args")
}

func TestIssueTokenPairRejectsSecretClaimsConfiguredForAnotherDomain(t *testing.T) {
	claims := NewClaims("user-1", "用户一")
	require.NoError(t, claims.ConfigureSecretData("auth-access-secret", types.AuthTypeUser))
	require.NoError(t, claims.AddSecretData("api_key", "private-api-key"))

	_, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeManage, IssuedAt: time.Now().UTC(),
		AccessSecret: "manage-access-secret", AccessExpireSeconds: 3600,
	})
	require.ErrorContains(t, err, "秘密 Claim")
}

func TestIssueTokenPairRejectsIgnoredSecretClaimError(t *testing.T) {
	claims := NewClaims("user-1", "用户一")
	_ = claims.AddSecretData("api_key", "private-api-key")

	_, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeUser, IssuedAt: time.Now().UTC(),
		AccessSecret: "access-secret", AccessExpireSeconds: 3600,
	})
	require.ErrorContains(t, err, "秘密 Claim")
	_, err = claims.GetToken("access-secret", 3600)
	require.ErrorContains(t, err, "秘密 Claim")
}

func TestValidateAccessTokenRejectsTamperedSecretClaim(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := NewClaims("user-1", "用户一")
	require.NoError(t, claims.ConfigureSecretData("access-secret", types.AuthTypeUser))
	require.NoError(t, claims.AddSecretData("api_key", "private-api-key"))
	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeUser, IssuedAt: now,
		AccessSecret: "access-secret", AccessExpireSeconds: 3600,
	})
	require.NoError(t, err)
	raw := parseTokenClaims(t, pair.AccessToken, "access-secret")
	secretArgs := raw["secret_args"].(map[string]interface{})
	secretArgs["api_key"] = secretArgs["api_key"].(string) + "x"
	tampered := signTokenClaims(t, "access-secret", raw)

	_, err = ValidateAccessToken(tampered, "access-secret", types.AuthTypeUser, now.Add(time.Minute))
	require.ErrorContains(t, err, "秘密 Claim")
}

func mustJSON(t *testing.T, value interface{}) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

func TestIssueTokenPairCarriesCasdoorIdentityInBothTokens(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	identity := types.AuthIdentity{
		UID:             "user-1",
		Username:        "用户一",
		AuthType:        types.AuthTypeUser,
		Provider:        types.AuthProviderCasdoor,
		ProviderSubject: "alice",
		Generation:      7,
		IssuedAt:        now,
		ExpiresAt:       now.Add(2 * time.Hour),
	}
	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims:               NewClaims(identity.UID, identity.Username),
		Identity:             identity,
		AuthType:             identity.AuthType,
		IssuedAt:             now,
		AccessSecret:         "access-secret",
		AccessExpireSeconds:  7200,
		RefreshSecret:        "refresh-secret",
		RefreshExpireSeconds: 86400,
		IssueRefresh:         true,
	})
	require.NoError(t, err)

	access, err := ValidateAccessToken(pair.AccessToken, "access-secret", types.AuthTypeUser, now.Add(time.Minute))
	require.NoError(t, err)
	refresh, err := ValidateRefreshToken(pair.RefreshToken, "refresh-secret", types.AuthTypeUser, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, identity.Provider, access.Identity.Provider)
	require.Equal(t, identity.ProviderSubject, access.Identity.ProviderSubject)
	require.Equal(t, identity.Generation, access.Identity.Generation)
	require.Equal(t, identity.Provider, refresh.Identity.Provider)
	require.Equal(t, identity.ProviderSubject, refresh.Identity.ProviderSubject)
	require.Equal(t, identity.Generation, refresh.Identity.Generation)
}

func TestCasdoorTokenPreservesUint64Generation(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	generation := uint64(1<<53 + 17)
	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims:              NewClaims("user-1", "用户一"),
		Identity:            types.AuthIdentity{UID: "user-1", Username: "用户一", AuthType: types.AuthTypeUser, Provider: types.AuthProviderCasdoor, ProviderSubject: "alice", Generation: generation},
		AuthType:            types.AuthTypeUser,
		IssuedAt:            now,
		AccessSecret:        "access-secret",
		AccessExpireSeconds: 7200,
	})
	require.NoError(t, err)

	access, err := ValidateAccessToken(pair.AccessToken, "access-secret", types.AuthTypeUser, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, generation, access.Identity.Generation)
}

func TestCasdoorTokenWithoutSubjectOrGenerationFailsClosed(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	for _, missing := range []string{"provider_subject", "auth_generation"} {
		t.Run(missing, func(t *testing.T) {
			claims := jwt.MapClaims{
				"uid": "user-1", "auth_type": "auth", "token_use": "access",
				"auth_provider": "casdoor", "provider_subject": "alice", "auth_generation": 1,
				"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
			}
			delete(claims, missing)
			token := signTokenClaims(t, "access-secret", claims)
			_, err := ValidateAccessToken(token, "access-secret", types.AuthTypeUser, now)
			require.ErrorContains(t, err, "Claims")
		})
	}
}

func TestIssueTokenPairRejectsMismatchedIdentity(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	_, err := IssueTokenPair(TokenIssueRequest{
		Claims:              NewClaims("user-1", "用户一"),
		Identity:            types.AuthIdentity{UID: "other", AuthType: types.AuthTypeUser, Provider: types.AuthProviderCasdoor, ProviderSubject: "alice"},
		AuthType:            types.AuthTypeUser,
		IssuedAt:            now,
		AccessSecret:        "access-secret",
		AccessExpireSeconds: 7200,
	})
	require.ErrorContains(t, err, "Identity")
}

func TestIssueTokenPairRejectsHookOverrideOfReservedClaims(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := NewClaims("user-1", "用户一")
	claims.AddData("auth_type", "manage")

	_, err := IssueTokenPair(TokenIssueRequest{
		Claims:              claims,
		AuthType:            types.AuthTypeUser,
		IssuedAt:            now,
		AccessSecret:        "access-secret",
		AccessExpireSeconds: 7200,
	})

	require.ErrorContains(t, err, "保留Claim")
}

func TestIssueTokenPairCarriesOnlyManageRoleCodesInAccessToken(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := NewClaims("manager-1", "管理员")
	require.NoError(t, claims.SetManageRoles([]types.ManageRoleRef{
		{Code: "ops.approver"},
		{Code: types.ManageRoleViewer},
		{Code: "ops.approver"},
	}))

	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeManage, IssuedAt: now,
		AccessSecret: "manage-access-secret", AccessExpireSeconds: 3600,
		RefreshSecret: "manage-refresh-secret", RefreshExpireSeconds: 7200, IssueRefresh: true,
	})
	require.NoError(t, err)

	access := parseTokenClaims(t, pair.AccessToken, "manage-access-secret")
	refresh := parseTokenClaims(t, pair.RefreshToken, "manage-refresh-secret")
	require.Equal(t, `["core.viewer","ops.approver"]`, access[types.ManageRolesClaim])
	require.NotContains(t, refresh, types.ManageRolesClaim)
	require.NotContains(t, access, "permissions")
	require.NotContains(t, access, "path")
	require.NotContains(t, access, "command")
}

func TestManageTestIdentityMarkerIsSignedOnlyIntoRefreshToken(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := NewClaims("test-manager", "")
	require.NoError(t, claims.SetManageRoles([]types.ManageRoleRef{{Code: types.ManageRoleSystemAdmin}}))

	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeManage, IssuedAt: now,
		AccessSecret: "manage-access-secret", AccessExpireSeconds: 3600,
		RefreshSecret: "manage-refresh-secret", RefreshExpireSeconds: 7200,
		IssueRefresh: true, ManageTestIdentity: true,
	})
	require.NoError(t, err)

	access := parseTokenClaims(t, pair.AccessToken, "manage-access-secret")
	refresh := parseTokenClaims(t, pair.RefreshToken, "manage-refresh-secret")
	require.NotContains(t, access, manageTestIdentityClaim)
	require.Equal(t, true, refresh[manageTestIdentityClaim])
	verified, err := ValidateRefreshToken(
		pair.RefreshToken, "manage-refresh-secret", types.AuthTypeManage, now.Add(time.Minute),
	)
	require.NoError(t, err)
	require.True(t, verified.ManageTestIdentity)
}

func TestValidateRefreshTokenRejectsInvalidManageTestIdentityMarker(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	claims := jwt.MapClaims{
		"uid": "user-1", "auth_type": "auth", "token_use": "refresh",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		manageTestIdentityClaim: true,
	}
	token := signTokenClaims(t, "refresh-secret", claims)

	_, err := ValidateRefreshToken(token, "refresh-secret", types.AuthTypeUser, now.Add(time.Minute))
	require.ErrorContains(t, err, manageTestIdentityClaim)
}

func TestIssueTokenPairRejectsHookOverrideOfManageRolesClaim(t *testing.T) {
	claims := NewClaims("manager-1", "管理员")
	claims.AddData(types.ManageRolesClaim, `["core.system_admin"]`)

	_, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeManage, IssuedAt: time.Now().UTC(),
		AccessSecret: "manage-access-secret", AccessExpireSeconds: 3600,
	})
	require.ErrorContains(t, err, "保留Claim")
}

func TestIssueTokenPairRejectsManageRolesOnAnotherAuthDomain(t *testing.T) {
	claims := NewClaims("user-1", "用户")
	require.NoError(t, claims.SetManageRoles([]types.ManageRoleRef{{Code: types.ManageRoleViewer}}))

	_, err := IssueTokenPair(TokenIssueRequest{
		Claims: claims, AuthType: types.AuthTypeUser, IssuedAt: time.Now().UTC(),
		AccessSecret: "access-secret", AccessExpireSeconds: 3600,
	})
	require.Error(t, err)
}

func TestValidateRefreshTokenRejectsAccessToken(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "refresh-secret", jwt.MapClaims{
		"uid":       "user-1",
		"auth_type": "auth",
		"token_use": "access",
		"iat":       now.Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	_, err := ValidateRefreshToken(token, "refresh-secret", types.AuthTypeUser, now)
	require.Error(t, err)
}

func TestValidateAccessTokenUsesExplicitAuthType(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "access-secret", jwt.MapClaims{
		"uid":       "manager-1",
		"uname":     "管理员",
		"auth_type": "manage",
		"token_use": "access",
		"iat":       now.Add(-time.Minute).Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	verified, err := ValidateAccessToken(token, "access-secret", types.AuthTypeManage, now)
	require.NoError(t, err)
	require.Equal(t, "manager-1", verified.UID)
	require.Equal(t, "管理员", verified.Username)
	require.Equal(t, types.AuthTypeManage, verified.AuthType)
}

func TestValidateAccessTokenRejectsWrongAuthType(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "access-secret", jwt.MapClaims{
		"uid":       "manager-1",
		"auth_type": "manage",
		"token_use": "access",
		"iat":       now.Add(-time.Minute).Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	_, err := ValidateAccessToken(token, "access-secret", types.AuthTypeUser, now)
	require.Error(t, err)
}

func TestValidateRefreshTokenRejectsWrongAuthType(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "refresh-secret", jwt.MapClaims{
		"uid":       "user-1",
		"auth_type": "auth",
		"token_use": "refresh",
		"iat":       now.Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	_, err := ValidateRefreshToken(token, "refresh-secret", types.AuthTypeManage, now)
	require.Error(t, err)
}

func TestValidateRefreshTokenRejectsWrongSecret(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "refresh-secret", jwt.MapClaims{
		"uid":       "user-1",
		"auth_type": "auth",
		"token_use": "refresh",
		"iat":       now.Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	_, err := ValidateRefreshToken(token, "wrong-secret", types.AuthTypeUser, now)
	require.Error(t, err)
}

func TestValidateRefreshTokenReturnsVerifiedIdentity(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "refresh-secret", jwt.MapClaims{
		"uid":       "user-1",
		"uname":     "用户一",
		"auth_type": "manage",
		"token_use": "refresh",
		"iat":       now.Add(-time.Minute).Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	verified, err := ValidateRefreshToken(token, "refresh-secret", types.AuthTypeManage, now)
	require.NoError(t, err)
	require.Equal(t, "user-1", verified.UID)
	require.Equal(t, "用户一", verified.Username)
	require.Equal(t, types.AuthTypeManage, verified.AuthType)
	require.Equal(t, now.Add(time.Hour), verified.ExpiresAt)
}

func TestValidateRefreshTokenRejectsFutureIssuedAt(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	token := signTokenClaims(t, "refresh-secret", jwt.MapClaims{
		"uid":       "user-1",
		"auth_type": "auth",
		"token_use": "refresh",
		"iat":       now.Add(time.Minute).Unix(),
		"exp":       now.Add(time.Hour).Unix(),
	})

	_, err := ValidateRefreshToken(token, "refresh-secret", types.AuthTypeUser, now)
	require.Error(t, err)
}

func parseTokenClaims(t *testing.T, tokenString, secret string) jwt.MapClaims {
	t.Helper()
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithoutClaimsValidation(),
	)
	token, err := parser.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		return []byte(secret), nil
	})
	require.NoError(t, err)
	require.True(t, token.Valid)
	claims, ok := token.Claims.(jwt.MapClaims)
	require.True(t, ok)
	return claims
}

func signTokenClaims(t *testing.T, secret string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(secret))
	require.NoError(t, err)
	return signed
}

func TestCasdoorTokenPreservesSignedAuthorityService(t *testing.T) {
	issuedAt := time.Unix(1_700_000_000, 0).UTC()
	response, err := IssueTokenPair(TokenIssueRequest{
		Claims: NewClaims("user-1", "Alice"),
		Identity: types.AuthIdentity{
			UID:              "user-1",
			Username:         "Alice",
			AuthType:         types.AuthTypeManage,
			Provider:         types.AuthProviderCasdoor,
			ProviderSubject:  "alice",
			Generation:       3,
			AuthorityService: " Orders ",
		},
		AuthType:             types.AuthTypeManage,
		IssuedAt:             issuedAt,
		AccessSecret:         "access-secret",
		AccessExpireSeconds:  600,
		RefreshSecret:        "refresh-secret",
		RefreshExpireSeconds: 3600,
		IssueRefresh:         true,
	})
	require.NoError(t, err)

	now := issuedAt.Add(100 * time.Second)
	access, err := ValidateAccessToken(response.AccessToken, "access-secret", types.AuthTypeManage, now)
	require.NoError(t, err)
	refresh, err := ValidateRefreshToken(response.RefreshToken, "refresh-secret", types.AuthTypeManage, now)
	require.NoError(t, err)
	require.Equal(t, "orders", access.Identity.AuthorityService)
	require.Equal(t, "orders", refresh.Identity.AuthorityService)
}

func TestNonCasdoorTokenRejectsAuthorityServiceClaim(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, tokenUse := range []string{"access", "refresh"} {
		t.Run(tokenUse, func(t *testing.T) {
			claims := jwt.MapClaims{
				"uid": "user-1", "uname": "Alice", "auth_type": "manage",
				"token_use": tokenUse, "auth_authority_service": "orders",
				"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
			}
			token := signTokenClaims(t, tokenUse+"-secret", claims)
			var err error
			if tokenUse == "access" {
				_, err = ValidateAccessToken(token, "access-secret", types.AuthTypeManage, now.Add(time.Minute))
			} else {
				_, err = ValidateRefreshToken(token, "refresh-secret", types.AuthTypeManage, now.Add(time.Minute))
			}
			require.ErrorContains(t, err, "auth_authority_service")
		})
	}
}

func TestCasdoorTokenRejectsAmbiguousAuthorityService(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, authority := range []interface{}{"", "   ", "\t"} {
		t.Run(fmt.Sprintf("%q", authority), func(t *testing.T) {
			claims := jwt.MapClaims{
				"uid": "user-1", "uname": "Alice", "auth_type": "manage",
				"token_use": "access", "auth_provider": "casdoor",
				"provider_subject": "alice", "auth_generation": 3,
				"auth_authority_service": authority,
				"iat":                    now.Unix(), "exp": now.Add(time.Hour).Unix(),
			}
			token := signTokenClaims(t, "access-secret", claims)
			_, err := ValidateAccessToken(token, "access-secret", types.AuthTypeManage, now.Add(time.Minute))
			require.ErrorContains(t, err, "auth_authority_service")
		})
	}
}

func TestValidateAccessTokenCacheHitExpiryAndMutationIsolation(t *testing.T) {
	now := time.Unix(1_900_000_000, 0).UTC()
	secret := "cache-test-secret"
	claims := NewClaims("user-cache-1", "缓存用户")
	claims.AddData("role", "vip")
	require.NoError(t, claims.ConfigureSecretData(secret, types.AuthTypeUser))
	require.NoError(t, claims.AddSecretData("api_key", "secret-val"))

	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims:              claims,
		AuthType:            types.AuthTypeUser,
		IssuedAt:            now,
		AccessSecret:        secret,
		AccessExpireSeconds: 120,
	})
	require.NoError(t, err)

	secretHash := sha256.Sum256([]byte(secret))
	key := accessTokenCacheKey{
		expectedAuthType: types.AuthTypeUser,
		token:            pair.AccessToken,
		secretHash:       secretHash,
	}
	shard := &verifiedAccessTokenCache[accessTokenCacheShardIndex(pair.AccessToken, types.AuthTypeUser, secretHash)]

	// 第一次验证应写入缓存。
	first, err := ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeUser, now.Add(10*time.Second))
	require.NoError(t, err)
	require.Equal(t, "vip", first.Claims["role"])
	require.Equal(t, "secret-val", first.SecretClaims["api_key"])

	// 调用方修改返回 map 不得污染缓存副本。
	first.Claims["role"] = "tampered"
	first.Claims["extra"] = "injected"
	first.SecretClaims["api_key"] = "tampered-secret"

	second, err := ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeUser, now.Add(20*time.Second))
	require.NoError(t, err)
	require.Equal(t, "vip", second.Claims["role"])
	require.NotContains(t, second.Claims, "extra")
	require.Equal(t, "secret-val", second.SecretClaims["api_key"])

	// 人工 now 达到过期或早于签发时间时必须绕过命中并拒绝。
	_, err = ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeUser, now.Add(120*time.Second))
	require.ErrorContains(t, err, "过期")
	_, err = ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeUser, now.Add(-time.Second))
	require.ErrorContains(t, err, "过期")

	// 错误 secret 或错误 authType 不得命中缓存。
	_, err = ValidateAccessToken(pair.AccessToken, "wrong-secret", types.AuthTypeUser, now.Add(10*time.Second))
	require.Error(t, err)
	_, err = ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeManage, now.Add(10*time.Second))
	require.Error(t, err)

	// 2s TTL 过期后重新解析并刷新缓存时间戳。
	shard.mu.Lock()
	entry := shard.entries[key]
	require.NotNil(t, entry)
	expiredAt := time.Now().Add(-3 * time.Second)
	shard.entries[key] = &accessTokenCacheEntry{
		identity:      entry.identity,
		issuedAtUnix:  entry.issuedAtUnix,
		expiresAtUnix: entry.expiresAtUnix,
		cachedMono:    expiredAt,
	}
	shard.mu.Unlock()

	third, err := ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeUser, now.Add(30*time.Second))
	require.NoError(t, err)
	require.Equal(t, "vip", third.Claims["role"])

	shard.mu.RLock()
	refreshed := shard.entries[key]
	shard.mu.RUnlock()
	require.NotNil(t, refreshed)
	require.True(t, refreshed.cachedMono.After(expiredAt))
}

func TestValidateAccessTokenCacheBoundedAndConcurrent(t *testing.T) {
	var testShard accessTokenCacheShard
	for i := 0; i < accessTokenCacheMaxPerShard+50; i++ {
		k := accessTokenCacheKey{
			expectedAuthType: types.AuthTypeUser,
			token:            fmt.Sprintf("tok-%d", i),
		}
		putCachedAccessToken(&testShard, k, &accessTokenCacheEntry{
			identity:      &AccessTokenIdentity{UID: fmt.Sprintf("u-%d", i)},
			issuedAtUnix:  1,
			expiresAtUnix: 9999999999,
			cachedMono:    time.Now(),
		})
	}
	require.LessOrEqual(t, len(testShard.entries), accessTokenCacheMaxPerShard)

	now := time.Unix(1_900_000_000, 0).UTC()
	secret := "concurrent-cache-secret"
	pair, err := IssueTokenPair(TokenIssueRequest{
		Claims:              NewClaims("user-race", "并发用户"),
		AuthType:            types.AuthTypeUser,
		IssuedAt:            now,
		AccessSecret:        secret,
		AccessExpireSeconds: 300,
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				id, err := ValidateAccessToken(pair.AccessToken, secret, types.AuthTypeUser, now.Add(time.Second))
				require.NoError(t, err)
				id.Claims["mut"] = i
			}
		}()
	}
	wg.Wait()
}
