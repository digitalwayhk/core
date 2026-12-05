package safe

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/golang-jwt/jwt/v4"
)

const (
	authAuthorityServiceClaim   = "auth_authority_service"
	manageTestIdentityClaim     = "manage_test_identity"
	accessTokenCacheShards      = 64
	accessTokenCacheTTL         = 2 * time.Second
	accessTokenCacheMaxPerShard = 256
)

type accessTokenCacheKey struct {
	expectedAuthType types.AuthType
	token            string
	secretHash       [32]byte
}

type accessTokenCacheEntry struct {
	identity      *AccessTokenIdentity
	issuedAtUnix  int64
	expiresAtUnix int64
	cachedMono    time.Time
}

type accessTokenCacheShard struct {
	mu      sync.RWMutex
	entries map[accessTokenCacheKey]*accessTokenCacheEntry
}

var verifiedAccessTokenCache [accessTokenCacheShards]accessTokenCacheShard

// TokenPairResponse 是 Callback、TestToken 和 Refresh 共用的 Token 响应。
type TokenPairResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	TokenType        string `json:"token_type"`
	AccessExpiresIn  int64  `json:"access_expires_in"`
	RefreshExpiresIn int64  `json:"refresh_expires_in,omitempty"`
}

// TokenIssueRequest 包含签名 Token 所需的全部已验证输入。
type TokenIssueRequest struct {
	Claims               *Claims
	Identity             types.AuthIdentity
	AuthType             types.AuthType
	IssuedAt             time.Time
	AccessSecret         string
	AccessExpireSeconds  int64
	RefreshSecret        string
	RefreshExpireSeconds int64
	IssueRefresh         bool
	// ManageTestIdentity 只允许 Core Manage TestToken 签发链设置。
	ManageTestIdentity bool
}

// RefreshTokenIdentity 是从已验证 Refresh Token 中提取的不可信任边界后身份。
type RefreshTokenIdentity struct {
	UID       string
	Username  string
	AuthType  types.AuthType
	IssuedAt  time.Time
	ExpiresAt time.Time
	Identity  types.AuthIdentity
	Claims    map[string]interface{}
	// ManageTestIdentity 只由 Core TestToken 签发链写入并从 Refresh Token 恢复。
	ManageTestIdentity bool
}

// AccessTokenIdentity 是从已验证 Access Token 中提取的身份。
type AccessTokenIdentity struct {
	UID          string
	Username     string
	AuthType     types.AuthType
	IssuedAt     time.Time
	ExpiresAt    time.Time
	Identity     types.AuthIdentity
	Claims       map[string]interface{}
	SecretClaims map[string]string `json:"-"`
}

var reservedTokenClaims = map[string]struct{}{
	"uid": {}, "uname": {}, "auth_type": {}, "token_use": {}, "iat": {}, "exp": {},
	"auth_provider": {}, "provider_subject": {}, "auth_generation": {},
	authAuthorityServiceClaim: {}, "args": {}, "secret_args": {},
	manageTestIdentityClaim: {},
	authIdentityUIDClaim:    {},
	types.ManageRolesClaim:  {},
}

// IssueTokenPair 使用同一 IssuedAt 颁发 Access Token 和可选的 Refresh Token。
func IssueTokenPair(req TokenIssueRequest) (TokenPairResponse, error) {
	if err := validateTokenIssueRequest(req); err != nil {
		return TokenPairResponse{}, err
	}

	accessClaims := baseTokenClaims(req.Claims.wireUID(), req.Claims.Uname, req.AuthType, "access", req.IssuedAt, req.AccessExpireSeconds)
	addTokenIdentityUID(accessClaims, req.Claims)
	for key, value := range req.Claims.Args {
		accessClaims[key] = value
	}
	if req.Claims.manageRoles != "" {
		accessClaims[types.ManageRolesClaim] = req.Claims.manageRoles
	}
	if len(req.Claims.secretArgs) > 0 {
		accessClaims[secretArgsClaim] = cloneStringMap(req.Claims.secretArgs)
	}
	addIdentityClaims(accessClaims, req.Identity)
	accessToken, err := signMapClaims(accessClaims, req.AccessSecret)
	if err != nil {
		return TokenPairResponse{}, fmt.Errorf("签名 Access Token 失败: %w", err)
	}

	response := TokenPairResponse{
		AccessToken:     accessToken,
		TokenType:       "Bearer",
		AccessExpiresIn: req.AccessExpireSeconds,
	}
	if !req.IssueRefresh {
		return response, nil
	}

	refreshClaims := baseTokenClaims(req.Claims.wireUID(), req.Claims.Uname, req.AuthType, "refresh", req.IssuedAt, req.RefreshExpireSeconds)
	addTokenIdentityUID(refreshClaims, req.Claims)
	addIdentityClaims(refreshClaims, req.Identity)
	if req.ManageTestIdentity {
		refreshClaims[manageTestIdentityClaim] = true
	}
	refreshToken, err := signMapClaims(refreshClaims, req.RefreshSecret)
	if err != nil {
		return TokenPairResponse{}, fmt.Errorf("签名 Refresh Token 失败: %w", err)
	}
	response.RefreshToken = refreshToken
	response.RefreshExpiresIn = req.RefreshExpireSeconds
	return response, nil
}

func validateTokenIssueRequest(req TokenIssueRequest) error {
	if req.Claims == nil || req.Claims.Uid == "" {
		return errors.New("颁发 Token 时 UID 不能为空")
	}
	if req.Claims.tokenUIDErr != nil {
		return req.Claims.tokenUIDErr
	}
	if req.Claims.tokenUID != "" && req.AuthType != types.AuthTypeUser {
		return errors.New("仅普通用户 Token 允许展示 UID")
	}
	if req.AuthType != types.AuthTypeUser && req.AuthType != types.AuthTypeManage && req.AuthType != types.AuthTypeServerManage {
		return errors.New("颁发 Token 时认证类型无效")
	}
	if req.IssuedAt.IsZero() {
		return errors.New("颁发 Token 时 IssuedAt 不能为空")
	}
	if req.AccessSecret == "" || req.AccessExpireSeconds <= 0 {
		return errors.New("Access Token 密钥或超时无效")
	}
	for key := range req.Claims.Args {
		if _, reserved := reservedTokenClaims[key]; reserved {
			return fmt.Errorf("认证Hook不能覆盖保留Claim %q", key)
		}
	}
	if req.Claims.manageRoles != "" && req.AuthType != types.AuthTypeManage {
		return errors.New("Manage RoleCode Claim 只能用于 Manage Token")
	}
	if req.ManageTestIdentity && (req.AuthType != types.AuthTypeManage || req.Identity.Provider != "") {
		return errors.New("Manage TestToken 身份标记无效")
	}
	if err := req.Claims.validateSecretContext(req.AccessSecret, req.AuthType); err != nil {
		return fmt.Errorf("秘密 Claim 无效: %w", err)
	}
	if err := validateIssueIdentity(req); err != nil {
		return err
	}
	if !req.IssueRefresh {
		return nil
	}
	if req.AuthType == types.AuthTypeServerManage {
		return errors.New("servermanage 不允许颁发 Refresh Token")
	}
	if req.RefreshSecret == "" || req.RefreshExpireSeconds <= 0 {
		return errors.New("Refresh Token 密钥或超时无效")
	}
	if req.AccessSecret == req.RefreshSecret {
		return errors.New("Access Token 与 Refresh Token 必须使用不同密钥")
	}
	return nil
}

func validateIssueIdentity(req TokenIssueRequest) error {
	identity := req.Identity
	if identity.UID != "" && identity.UID != req.Claims.Uid {
		return errors.New("Token Identity UID与Claims不一致")
	}
	if identity.Username != "" && identity.Username != req.Claims.Uname {
		return errors.New("Token Identity Username与Claims不一致")
	}
	if identity.AuthType != "" && identity.AuthType != req.AuthType {
		return errors.New("Token Identity AuthType与签发类型不一致")
	}
	if strings.TrimSpace(identity.AuthorityService) != "" && identity.Provider != types.AuthProviderCasdoor {
		return errors.New("非Casdoor Token Identity不能携带AuthorityService")
	}
	if identity.Provider == "" {
		if identity.ProviderSubject != "" || identity.Generation != 0 {
			return errors.New("Token Identity Provider不完整")
		}
		return nil
	}
	if identity.ProviderSubject == "" {
		return errors.New("Token Identity ProviderSubject不能为空")
	}
	if identity.Provider == types.AuthProviderCasdoor && identity.UID == "" {
		return errors.New("Casdoor Token Identity UID不能为空")
	}
	return nil
}

func addIdentityClaims(claims jwt.MapClaims, identity types.AuthIdentity) {
	if identity.Provider == "" {
		return
	}
	claims["auth_provider"] = identity.Provider
	claims["provider_subject"] = identity.ProviderSubject
	if identity.Provider == types.AuthProviderCasdoor {
		claims["auth_generation"] = identity.Generation
		if authority := strings.ToLower(strings.TrimSpace(identity.AuthorityService)); authority != "" {
			claims[authAuthorityServiceClaim] = authority
		}
	}
}

func baseTokenClaims(uid, username string, authType types.AuthType, tokenUse string, issuedAt time.Time, expireSeconds int64) jwt.MapClaims {
	return jwt.MapClaims{
		"uid":       uid,
		"uname":     username,
		"auth_type": string(authType),
		"token_use": tokenUse,
		"iat":       issuedAt.Unix(),
		"exp":       issuedAt.Add(time.Duration(expireSeconds) * time.Second).Unix(),
	}
}

func signMapClaims(claims jwt.MapClaims, secret string) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(secret))
}

// ValidateAccessToken 验证签名、算法、用途、认证类型和有效期后返回身份。
func ValidateAccessToken(tokenString, secret string, expectedAuthType types.AuthType, now time.Time) (*AccessTokenIdentity, error) {
	if tokenString == "" || secret == "" || now.IsZero() {
		return nil, errors.New("Access Token 验证参数无效")
	}
	if expectedAuthType != types.AuthTypeUser && expectedAuthType != types.AuthTypeManage && expectedAuthType != types.AuthTypeServerManage {
		return nil, errors.New("Access Token 认证类型无效")
	}

	secretHash := sha256.Sum256([]byte(secret))
	cacheKey := accessTokenCacheKey{
		expectedAuthType: expectedAuthType,
		token:            tokenString,
		secretHash:       secretHash,
	}
	shard := &verifiedAccessTokenCache[accessTokenCacheShardIndex(tokenString, expectedAuthType, secretHash)]
	if cached := getCachedAccessToken(shard, cacheKey, now); cached != nil {
		return cached, nil
	}

	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithJSONNumber(),
		jwt.WithoutClaimsValidation(),
	)
	token, err := parser.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		if token.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("Access Token 签名算法无效")
		}
		return []byte(secret), nil
	})
	if err != nil || token == nil || !token.Valid {
		return nil, errors.New("Access Token 签名无效")
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("Access Token Claims 无效")
	}

	uid, _ := claims["uid"].(string)
	uid, identityErr := tokenAuthenticationUID(claims, expectedAuthType, uid)
	if identityErr != nil {
		return nil, identityErr
	}
	username, _ := claims["uname"].(string)
	authType, _ := claims["auth_type"].(string)
	tokenUse, _ := claims["token_use"].(string)
	issuedAt, iatOK := numericDate(claims["iat"])
	expiresAt, expOK := numericDate(claims["exp"])
	if uid == "" || tokenUse != "access" || authType != string(expectedAuthType) || !iatOK || !expOK {
		return nil, errors.New("Access Token Claims 不完整")
	}
	if expiresAt <= now.Unix() || issuedAt > now.Unix() || issuedAt > expiresAt {
		return nil, errors.New("Access Token 已过期或时间无效")
	}
	identity, err := tokenIdentity(claims, expectedAuthType, uid, username, issuedAt, expiresAt)
	if err != nil {
		return nil, fmt.Errorf("Access Token Claims 不完整: %w", err)
	}
	secretClaims, err := decryptSecretClaims(claims[secretArgsClaim], secret, uid, expectedAuthType)
	if err != nil {
		return nil, fmt.Errorf("秘密 Claim 无效: %w", err)
	}
	publicClaims := types.CloneAuthClaims(map[string]interface{}(claims))
	delete(publicClaims, secretArgsClaim)

	cachedIdentity := &AccessTokenIdentity{
		UID:          uid,
		Username:     username,
		AuthType:     expectedAuthType,
		IssuedAt:     time.Unix(issuedAt, 0).UTC(),
		ExpiresAt:    time.Unix(expiresAt, 0).UTC(),
		Identity:     identity,
		Claims:       publicClaims,
		SecretClaims: types.CloneSecretClaims(secretClaims),
	}
	putCachedAccessToken(shard, cacheKey, &accessTokenCacheEntry{
		identity:      cachedIdentity,
		issuedAtUnix:  issuedAt,
		expiresAtUnix: expiresAt,
		cachedMono:    time.Now(),
	})
	return cloneAccessTokenIdentity(cachedIdentity), nil
}

func getCachedAccessToken(shard *accessTokenCacheShard, key accessTokenCacheKey, now time.Time) *AccessTokenIdentity {
	shard.mu.RLock()
	entry := shard.entries[key]
	shard.mu.RUnlock()
	if entry == nil {
		return nil
	}
	elapsed := time.Since(entry.cachedMono)
	nowUnix := now.Unix()
	if elapsed < 0 || elapsed >= accessTokenCacheTTL || entry.expiresAtUnix <= nowUnix || entry.issuedAtUnix > nowUnix {
		return nil
	}
	return cloneAccessTokenIdentity(entry.identity)
}

func putCachedAccessToken(shard *accessTokenCacheShard, key accessTokenCacheKey, entry *accessTokenCacheEntry) {
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if shard.entries == nil {
		shard.entries = make(map[accessTokenCacheKey]*accessTokenCacheEntry)
	}
	if _, exists := shard.entries[key]; !exists && len(shard.entries) >= accessTokenCacheMaxPerShard {
		var oldestKey accessTokenCacheKey
		var oldestTime time.Time
		hasOldest := false
		for k, existing := range shard.entries {
			if time.Since(existing.cachedMono) >= accessTokenCacheTTL {
				delete(shard.entries, k)
				continue
			}
			if !hasOldest || existing.cachedMono.Before(oldestTime) {
				oldestKey = k
				oldestTime = existing.cachedMono
				hasOldest = true
			}
		}
		if len(shard.entries) >= accessTokenCacheMaxPerShard && hasOldest {
			delete(shard.entries, oldestKey)
		}
	}
	shard.entries[key] = entry
}

func cloneAccessTokenIdentity(src *AccessTokenIdentity) *AccessTokenIdentity {
	if src == nil {
		return nil
	}
	return &AccessTokenIdentity{
		UID:          src.UID,
		Username:     src.Username,
		AuthType:     src.AuthType,
		IssuedAt:     src.IssuedAt,
		ExpiresAt:    src.ExpiresAt,
		Identity:     src.Identity,
		Claims:       types.CloneAuthClaims(src.Claims),
		SecretClaims: types.CloneSecretClaims(src.SecretClaims),
	}
}

func accessTokenCacheShardIndex(token string, expectedAuthType types.AuthType, secretHash [32]byte) int {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	h := uint64(offset)
	for i := 0; i < len(expectedAuthType); i++ {
		h ^= uint64(expectedAuthType[i])
		h *= prime
	}
	h ^= 0xff
	h *= prime
	for i := 0; i < len(token); i++ {
		h ^= uint64(token[i])
		h *= prime
	}
	h ^= 0xff
	h *= prime
	for _, b := range secretHash {
		h ^= uint64(b)
		h *= prime
	}
	return int(h & (accessTokenCacheShards - 1))
}

// ValidateRefreshToken 验证签名、算法、用途、认证类型和有效期后返回身份。
func ValidateRefreshToken(tokenString, secret string, expectedAuthType types.AuthType, now time.Time) (*RefreshTokenIdentity, error) {
	if tokenString == "" || secret == "" || now.IsZero() {
		return nil, errors.New("Refresh Token 验证参数无效")
	}
	if expectedAuthType != types.AuthTypeUser && expectedAuthType != types.AuthTypeManage {
		return nil, errors.New("Refresh Token 认证类型无效")
	}

	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithJSONNumber(),
		jwt.WithoutClaimsValidation(),
	)
	token, err := parser.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		if token.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("Refresh Token 签名算法无效")
		}
		return []byte(secret), nil
	})
	if err != nil || token == nil || !token.Valid {
		return nil, errors.New("Refresh Token 签名无效")
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("Refresh Token Claims 无效")
	}
	if _, exists := claims[secretArgsClaim]; exists {
		return nil, errors.New("Refresh Token 不允许包含秘密 Claim")
	}

	uid, _ := claims["uid"].(string)
	uid, identityErr := tokenAuthenticationUID(claims, expectedAuthType, uid)
	if identityErr != nil {
		return nil, identityErr
	}
	username, _ := claims["uname"].(string)
	authType, _ := claims["auth_type"].(string)
	tokenUse, _ := claims["token_use"].(string)
	issuedAt, iatOK := numericDate(claims["iat"])
	expiresAt, expOK := numericDate(claims["exp"])
	if uid == "" || tokenUse != "refresh" || authType != string(expectedAuthType) || !iatOK || !expOK {
		return nil, errors.New("Refresh Token Claims 不完整")
	}
	if expiresAt <= now.Unix() || issuedAt > now.Unix() || issuedAt > expiresAt {
		return nil, errors.New("Refresh Token 已过期或时间无效")
	}
	identity, err := tokenIdentity(claims, expectedAuthType, uid, username, issuedAt, expiresAt)
	if err != nil {
		return nil, fmt.Errorf("Refresh Token Claims 不完整: %w", err)
	}

	manageTestIdentity, err := manageTestIdentityFromClaims(claims, expectedAuthType, identity)
	if err != nil {
		return nil, fmt.Errorf("Refresh Token Claims 不完整: %w", err)
	}

	return &RefreshTokenIdentity{
		UID:                uid,
		Username:           username,
		AuthType:           expectedAuthType,
		IssuedAt:           time.Unix(issuedAt, 0).UTC(),
		ExpiresAt:          time.Unix(expiresAt, 0).UTC(),
		Identity:           identity,
		Claims:             types.CloneAuthClaims(map[string]interface{}(claims)),
		ManageTestIdentity: manageTestIdentity,
	}, nil
}

func manageTestIdentityFromClaims(
	claims jwt.MapClaims,
	authType types.AuthType,
	identity types.AuthIdentity,
) (bool, error) {
	raw, exists := claims[manageTestIdentityClaim]
	if !exists {
		return false, nil
	}
	marked, ok := raw.(bool)
	if !ok || !marked || authType != types.AuthTypeManage || identity.Provider != "" {
		return false, errors.New("manage_test_identity无效")
	}
	return true, nil
}

func tokenIdentity(
	claims jwt.MapClaims,
	authType types.AuthType,
	uid, username string,
	issuedAt, expiresAt int64,
) (types.AuthIdentity, error) {
	providerValue, providerPresent := claims["auth_provider"]
	provider, providerOK := providerValue.(string)
	subjectValue, subjectPresent := claims["provider_subject"]
	subject, subjectOK := subjectValue.(string)
	generationValue, generationPresent := claims["auth_generation"]
	generation, generationOK := numericUint(generationValue)
	authorityValue, authorityPresent := claims[authAuthorityServiceClaim]

	if providerPresent && (!providerOK || provider == "") {
		return types.AuthIdentity{}, errors.New("auth_provider无效")
	}
	if !providerPresent && (subjectPresent || generationPresent) {
		return types.AuthIdentity{}, errors.New("身份域Claims不完整")
	}
	if provider == types.AuthProviderCasdoor && (!subjectPresent || !subjectOK || subject == "" || !generationPresent || !generationOK) {
		return types.AuthIdentity{}, errors.New("Casdoor身份域Claims不完整")
	}
	if provider != "" && (!subjectPresent || !subjectOK || subject == "") {
		return types.AuthIdentity{}, errors.New("provider_subject无效")
	}
	if provider != types.AuthProviderCasdoor && generationPresent {
		return types.AuthIdentity{}, errors.New("非Casdoor Token不能携带auth_generation")
	}
	authorityService := ""
	if authorityPresent {
		if provider != types.AuthProviderCasdoor {
			return types.AuthIdentity{}, errors.New("非Casdoor Token不能携带auth_authority_service")
		}
		authority, ok := authorityValue.(string)
		if !ok {
			return types.AuthIdentity{}, errors.New("auth_authority_service无效")
		}
		authorityService = strings.ToLower(strings.TrimSpace(authority))
		if authorityService == "" {
			return types.AuthIdentity{}, errors.New("auth_authority_service无效")
		}
	}

	return types.AuthIdentity{
		UID:              uid,
		Username:         username,
		AuthType:         authType,
		Provider:         provider,
		ProviderSubject:  subject,
		Generation:       generation,
		AuthorityService: authorityService,
		IssuedAt:         time.Unix(issuedAt, 0).UTC(),
		ExpiresAt:        time.Unix(expiresAt, 0).UTC(),
	}, nil
}

func numericUint(value interface{}) (uint64, bool) {
	if number, ok := value.(json.Number); ok {
		result, err := strconv.ParseUint(number.String(), 10, 64)
		return result, err == nil
	}
	number, ok := numericDate(value)
	if !ok || number < 0 {
		return 0, false
	}
	return uint64(number), true
}

func numericDate(value interface{}) (int64, bool) {
	switch number := value.(type) {
	case float64:
		return int64(number), number == float64(int64(number))
	case int64:
		return number, true
	case int:
		return int64(number), true
	case jwt.NumericDate:
		return number.Unix(), true
	case json.Number:
		result, err := strconv.ParseInt(number.String(), 10, 64)
		return result, err == nil
	default:
		return 0, false
	}
}
