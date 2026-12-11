package state

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"time"

	"github.com/fido-device-onboard/go-fdo"
	"github.com/fido-device-onboard/go-fdo/protocol"
	"gorm.io/gorm"
)

// Compile-time check for interface implementation correctness
var _ interface {
	protocol.TokenService
	protocol.TokenVersionService
	protocol.TokenProtocolService
} = (*TokenService)(nil)

// TokenService implementation
type TokenService struct {
	DB *gorm.DB
}

type tokenKey struct{}

// Session stores session information
type Session struct {
	ID        []byte    `gorm:"primaryKey"`
	Protocol  int       `gorm:"type:integer;not null"`
	Version   *int      `gorm:"type:integer"`
	CreatedAt time.Time `gorm:"autoCreateTime:milli;not null;index:idx_sessions_created_at"`
}

// TableName specifies the table name for Session model
func (Session) TableName() string {
	return "sessions"
}

func InitTokenServiceDB(db *gorm.DB) (*TokenService, error) {
	state := &TokenService{
		DB: db,
	}
	// Auto-migrate all schemas
	err := state.DB.AutoMigrate(
		&Session{},
	)
	if err != nil {
		slog.Error("Failed to migrate database schema", "error", err)
		return nil, err
	}
	slog.Debug("Token service database initialized successfully")
	return state, nil
}

// NewToken creates a new session token
func (s TokenService) NewToken(ctx context.Context, proto protocol.Protocol) (string, error) {
	// Generate a random session ID
	sessionID := make([]byte, 32)
	if _, err := rand.Read(sessionID); err != nil {
		return "", fmt.Errorf("failed to generate session ID: %w", err)
	}

	// Create session record
	// Note: CreatedAt is automatically set by GORM due to autoCreateTime tag
	session := Session{
		ID:       sessionID,
		Protocol: int(proto),
	}

	if err := s.DB.WithContext(ctx).Create(&session).Error; err != nil {
		return "", fmt.Errorf("failed to create session: %w", err)
	}

	// Encode as base64 URL-safe
	token := base64.RawURLEncoding.EncodeToString(sessionID)
	return token, nil
}

// InvalidateToken removes a session
func (s TokenService) InvalidateToken(ctx context.Context) error {
	sessionID, ok := s.TokenFromContext(ctx)
	if !ok {
		return fdo.ErrInvalidSession
	}

	decoded, err := base64.RawURLEncoding.DecodeString(sessionID)
	if err != nil {
		return fdo.ErrInvalidSession
	}

	result := s.DB.WithContext(ctx).Where("id = ?", decoded).Delete(&Session{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fdo.ErrNotFound
	}

	return nil
}

// TokenContext injects a token into the context
func (s TokenService) TokenContext(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// TokenFromContext retrieves a token from the context
func (s TokenService) TokenFromContext(ctx context.Context) (string, bool) {
	token, ok := ctx.Value(tokenKey{}).(string)
	return token, ok
}

// getSessionID retrieves the decoded session ID from context
func (s TokenService) getSessionID(ctx context.Context) ([]byte, error) {
	token, ok := s.TokenFromContext(ctx)
	if !ok {
		return nil, fdo.ErrInvalidSession
	}

	sessionID, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, fdo.ErrInvalidSession
	}

	// Verify session exists
	var session Session
	if err := s.DB.WithContext(ctx).Where("id = ?", sessionID).First(&session).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fdo.ErrInvalidSession
		}
		return nil, err
	}

	return sessionID, nil
}

// SetTokenVersion records the FDO protocol version (101 or 200) the current
// session was started with. go-fdo's HTTP handler then rejects any later
// message of the session sent under a different version.
func (s TokenService) SetTokenVersion(ctx context.Context, version protocol.Version) error {
	sessionID, err := s.getSessionID(ctx)
	if err != nil {
		return err
	}
	v := int(version)
	return s.DB.WithContext(ctx).Model(&Session{}).Where("id = ?", sessionID).Update("version", &v).Error
}

// TokenVersion returns the FDO protocol version recorded for the current
// session. Sessions without one were started by a server that predates FDO
// 2.0 support, so they are FDO 1.01 sessions.
func (s TokenService) TokenVersion(ctx context.Context) (protocol.Version, error) {
	session, err := s.getSession(ctx)
	if err != nil {
		return 0, err
	}
	if session.Version == nil {
		return protocol.Version101, nil
	}
	return protocol.Version(*session.Version), nil //#nosec G115 -- only values written by SetTokenVersion
}

// TokenProtocol returns the protocol (DI, TO0, TO1, TO2) the current session
// was started for, so go-fdo's HTTP handler can reject messages of another
// protocol sent with the session's token.
func (s TokenService) TokenProtocol(ctx context.Context) (protocol.Protocol, error) {
	session, err := s.getSession(ctx)
	if err != nil {
		return 0, err
	}
	return protocol.Protocol(session.Protocol), nil //#nosec G115 -- only values written by NewToken
}

func (s TokenService) getSession(ctx context.Context) (*Session, error) {
	sessionID, err := s.getSessionID(ctx)
	if err != nil {
		return nil, err
	}
	var session Session
	if err := s.DB.WithContext(ctx).Where("id = ?", sessionID).First(&session).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fdo.ErrInvalidSession
		}
		return nil, err
	}
	return &session, nil
}

// CleanupExpiredSessions deletes all sessions older than the specified max age
// Returns the number of deleted sessions and any error encountered
func (s TokenService) CleanupExpiredSessions(ctx context.Context, maxAge time.Duration) (int64, error) {
	cutoffTime := time.Now().Add(-maxAge)
	result := s.DB.WithContext(ctx).Where("created_at < ?", cutoffTime).Delete(&Session{})
	if result.Error != nil {
		return 0, fmt.Errorf("failed to cleanup expired sessions: %w", result.Error)
	}
	if result.RowsAffected > 0 {
		slog.Debug("Cleaned up expired sessions", "count", result.RowsAffected, "maxAge", maxAge)
	}
	return result.RowsAffected, nil
}
