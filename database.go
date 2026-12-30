package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

// One dedicated database per account. Generation changes invalidate every
// outstanding selection, including those from an earlier gateway process.
type Account struct {
	ID         uint `gorm:"primaryKey"`
	Generation string
	Phase      string
	Sealed     []byte
	Deadline   time.Time
	UpdatedAt  time.Time
}
type Intent struct {
	ID         string `gorm:"primaryKey"`
	Generation string `gorm:"uniqueIndex:selection"`
	Request    string `gorm:"uniqueIndex:selection"`
	Product    string `gorm:"uniqueIndex:selection"`
	Store      string `gorm:"uniqueIndex:selection"`
	City       int    `gorm:"uniqueIndex:selection"`
	Item       []byte
	Quantity   int
	Preview    string `gorm:"uniqueIndex;default:null"`
	State      string

	OrderID   string
	UpdatedAt time.Time
}
type database struct {
	*gorm.DB
	box cipher.AEAD
}

var storage = errors.New("database_unavailable")
var credentials = errors.New("invalid_session_files")

func connect(dsn, secret string) (*database, error) { return openStore(dsn, secret, "mcp_") }
func openStore(dsn, secret, prefix string) (*database, error) {
	key, e := base64.StdEncoding.DecodeString(secret)
	if dsn == "" || e != nil || len(key) != 32 {
		return nil, invalid
	}
	block, _ := aes.NewCipher(key)
	box, _ := cipher.NewGCMWithRandomNonce(block)
	db, e := gorm.Open(postgres.Open(dsn), &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: prefix}, Logger: logger.Discard, DisableAutomaticPing: true})
	if e != nil {
		return nil, storage
	}
	pool, e := db.DB()
	if e != nil {
		return nil, storage
	}
	pool.SetMaxOpenConns(12)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tx := db.WithContext(ctx)
	if tx.AutoMigrate(&Account{}, &Intent{}) != nil || tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Account{ID: 1, Generation: newID(), Phase: "signed_out"}).Error != nil {
		pool.Close()
		return nil, storage
	}
	return &database{db, box}, nil
}

func (d *database) account(ctx context.Context) (Account, error) {
	var a Account
	if d.WithContext(ctx).First(&a, 1).Error != nil {
		return Account{}, storage
	}
	return a, nil
}
func (d *database) replace(ctx context.Context, old string, a Account) error {
	tx := d.WithContext(ctx).Model(&Account{}).Where(&Account{ID: 1, Generation: old}).Select("Generation", "Phase", "Sealed", "Deadline").Updates(&a)
	if tx.Error != nil || tx.RowsAffected != 1 {
		return storage
	}
	return nil
}

// A stale probe or a runner that already revoked this generation is a no-op.
func (d *database) expireAuthenticated(ctx context.Context, generation string) error {
	next := Account{Generation: newID(), Phase: "expired"}
	if d.WithContext(ctx).Model(&Account{}).
		Where(&Account{ID: 1, Generation: generation, Phase: "authenticated"}).
		Select("Generation", "Phase", "Sealed", "Deadline").Updates(&next).Error != nil {
		return storage
	}
	return nil
}

type vault struct {
	*database
	cmd   command
	files [2]string
}

func (v *vault) home(a Account) (command, error) {
	c := v.cmd
	dir, e := os.MkdirTemp(c.state, "session-")
	if e != nil {
		return command{}, credentials
	}
	c.state = dir
	if len(a.Sealed) == 0 {
		return c, nil
	}
	var pair [2]json.RawMessage
	raw, e := v.box.Open(nil, nil, a.Sealed, []byte(a.Generation))
	if e != nil || json.Unmarshal(raw, &pair) != nil {
		os.RemoveAll(dir)
		return command{}, credentials
	}
	for i, path := range v.files {
		dest := filepath.Join(dir, path)
		if os.MkdirAll(filepath.Dir(dest), 0700) != nil || os.WriteFile(dest, pair[i], 0600) != nil {
			os.RemoveAll(dir)
			return command{}, credentials
		}
	}
	return c, nil
}

// The adapter owns the file names. Infer roles from content without
// changing the array positions used to restore previously sealed pairs.
func stateRole(fields map[string]any) string {
	objects := []map[string]any{fields}
	for _, value := range fields {
		if nested, ok := value.(map[string]any); ok {
			objects = append(objects, nested)
		}
	}
	id := ""
	for _, object := range objects {
		raw, exists := object["device_token"]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if !ok || !valid(value) || (id != "" && id != value) {
			return "invalid_device"
		}
		id = value
	}
	if id != "" {
		return "device"
	}
	for _, value := range fields {
		if value != nil && value != "" {
			return "session"
		}
	}
	return "empty"
}

func (v *vault) capture(ctx context.Context, c command, generation string) ([]byte, error) {
	reject := func(code string) ([]byte, error) {
		requestLog(ctx).Warn("session.capture", "code", code)
		return nil, credentials
	}
	root, err := os.OpenRoot(c.state)
	if err != nil {
		return reject("root_unavailable")
	}
	defer root.Close()
	var pair [2]json.RawMessage
	var roles [2]string
	for i, path := range v.files {
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return reject("file_missing")
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return reject("file_invalid")
		}
		data, err := root.ReadFile(path)
		if err != nil {
			return reject("read_failed")
		}
		var fields map[string]any
		if json.Unmarshal(data, &fields) != nil {
			return reject("invalid_json")
		}
		roles[i] = stateRole(fields)
		switch roles[i] {
		case "empty", "invalid_device":
			return reject(roles[i])
		}
		pair[i] = data
	}
	if roles[0] == roles[1] {
		if roles[0] == "device" {
			return reject("ambiguous_device")
		}
		return reject("missing_device")
	}
	data, err := json.Marshal(pair)
	if err != nil {
		return reject("encode_failed")
	}
	return v.box.Seal(nil, nil, data, []byte(generation)), nil
}

func (v *vault) Run(ctx context.Context, args ...string) (reply, error) {
	var out reply
	var problem error
	err := v.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var a Account
		if tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&a, 1).Error != nil {
			return storage
		}
		if expected, ok := ctx.Value(accountKey{}).(string); ok && expected != a.Generation {
			return loginRequired
		}
		if a.Phase != "authenticated" && args[0] != "location-by-address" && args[0] != "hotword" {
			return loginRequired
		}
		c, e := v.home(a)
		if e != nil {
			return e
		}
		defer os.RemoveAll(c.state)
		if args[0] == "create-unpaid" {
			out, problem = c.submit(ctx, args[1:])
		} else {
			out, problem = c.Run(ctx, args...)
		}
		if a.Phase != "authenticated" {
			return nil
		}
		if errors.Is(problem, loginRequired) {
			return (&database{tx, v.box}).expireAuthenticated(ctx, a.Generation)
		}
		if problem != nil {
			return nil
		}
		sealed, e := v.capture(ctx, c, a.Generation)
		if e != nil {
			problem = credentials
			return (&database{tx, v.box}).expireAuthenticated(ctx, a.Generation)
		}
		return tx.Model(&a).Update("sealed", sealed).Error
	})
	if err != nil {
		if errors.Is(err, loginRequired) || errors.Is(err, credentials) {
			return reply{}, err
		}
		return reply{}, storage
	}
	return out, problem
}

type accountKey struct{}

func newVault(c command) (*vault, error) {
	var files [2]string
	paths := strings.Split(os.Getenv("CLI_STATE_FILES"), ",")
	if len(paths) != 2 || paths[0] == paths[1] || strings.HasPrefix(paths[0], paths[1]+"/") || strings.HasPrefix(paths[1], paths[0]+"/") {
		return nil, invalid
	}
	for i, name := range paths {
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
			return nil, invalid
		}
		files[i] = name
	}
	db, e := connect(os.Getenv("DATABASE_URL"), os.Getenv("STATE_KEY"))
	if e != nil {
		return nil, e
	}
	return &vault{db, c, files}, nil
}
