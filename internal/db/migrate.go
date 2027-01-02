package db

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	MigrateFormatV1     = "kids-migrate/v1"
	migrateManifestName = "manifest.json"
	migrateDBName       = "panel.db"
	migrateBrandDir     = "brand"
	migrateDocsDir      = "docs-assets"
	migrateSubKeyName   = SubTokenKeyFile
	MigrateIncomingDir  = "migrate-incoming"
	MigrateReadyName    = "ready"
	// MigrateApplyProgressName records how far ApplyStagedMigrate got
	// (audit B-1). Without it a crash mid-apply left a half-swapped data
	// dir that errored on every start and Fatalf-looped the panel.
	MigrateApplyProgressName = "apply-progress"
	// MaxExtractBytes caps uncompressed payload so a crafted archive cannot fill the disk.
	MaxExtractBytes int64 = 2 << 30
	// MaxExtractEntries caps the number of tar entries (audit B-S3) so a
	// flood of tiny files cannot exhaust inodes before the byte cap trips.
	MaxExtractEntries = 10000
	// StagedMigrateMaxAge bounds how long a staged snapshot may sit
	// unapplied (audit B-8). Both import paths restart the panel
	// immediately, so 24h is generous for a manual --no-restart staging;
	// beyond it the snapshot is stale relative to live writes and must
	// not silently overwrite them on some later unrelated restart.
	StagedMigrateMaxAge = 24 * time.Hour
)

// stageMu serializes StageIncoming against itself and against
// ApplyStagedMigrate (audit B-S4): two admins importing at once must
// never interleave copies into one mixed incoming snapshot.
var stageMu sync.Mutex

// Apply stage markers, in order. A stage counts as done when the
// progress file contains its name or a later stage.
const (
	applyStageBackup = "backup"
	applyStageDB     = "db"
	applyStageKey    = "key"
	applyStageBrand  = "brand"
	applyStageDocs   = "docs"
)

var applyStageOrder = []string{applyStageBackup, applyStageDB, applyStageKey, applyStageBrand, applyStageDocs}

func applyStageReached(progress, stage string) bool {
	pi, si := -1, -1
	for i, s := range applyStageOrder {
		if s == progress {
			pi = i
		}
		if s == stage {
			si = i
		}
	}
	return pi >= si && si >= 0
}

func readApplyProgress(inc string) string {
	b, err := os.ReadFile(filepath.Join(inc, MigrateApplyProgressName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeApplyProgress(inc, stage string) error {
	p := filepath.Join(inc, MigrateApplyProgressName)
	if err := writeFileSync(p, []byte(stage+"\n"), 0o600); err != nil {
		return err
	}
	return syncDir(inc)
}

// writeFileSync writes data and fsyncs before returning (audit B-S2).
func writeFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// syncDir fsyncs a directory so a rename/create inside it survives a
// power loss (audit B-S2).
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// MigrateManifest describes a lossless panel snapshot. File hashes are SHA-256 of
// the archived bytes (slash-separated paths, no leading "./").
type MigrateManifest struct {
	Format       string            `json:"format"`
	CreatedAt    int64             `json:"created_at"`
	PanelVersion string            `json:"panel_version"`
	Users        int               `json:"users"`
	Nodes        int               `json:"nodes"`
	Rules        int               `json:"rules"`
	Files        map[string]string `json:"files"`
}

func CountNodes(d *sql.DB) (int, error) {
	return count(d, `SELECT COUNT(*) FROM nodes`)
}

func CountRules(d *sql.DB) (int, error) {
	return count(d, `SELECT COUNT(*) FROM rules`)
}

// BundledMigrationNames is the panel binary's migration set, sorted.
func BundledMigrationNames() ([]string, error) {
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// WriteMigrateArchive writes a gzip tar of a consistent DB snapshot plus brand
// and docs-assets directories. d must already be migrated (the live panel DB).
// BuildMigrateArchive renders a whole .tgz archive into memory (used
// when the caller needs the bytes, e.g. to seal them with a passphrase
// before handing them out — audit B3).
func BuildMigrateArchive(d *sql.DB, brandDir, docsDir, panelVersion string) ([]byte, *MigrateManifest, error) {
	var buf bytes.Buffer
	man, err := WriteMigrateArchive(d, brandDir, docsDir, panelVersion, &buf)
	if err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), man, nil
}

func WriteMigrateArchive(d *sql.DB, brandDir, docsDir, panelVersion string, w io.Writer) (*MigrateManifest, error) {
	tmp, err := os.MkdirTemp("", "kids-migrate-export-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	snap := filepath.Join(tmp, migrateDBName)
	if err := Backup(d, snap); err != nil {
		return nil, fmt.Errorf("快照数据库: %w", err)
	}

	users, err := CountUsers(d)
	if err != nil {
		return nil, err
	}
	nodes, err := CountNodes(d)
	if err != nil {
		return nil, err
	}
	rules, err := CountRules(d)
	if err != nil {
		return nil, err
	}

	files := map[string]string{}
	dbHash, err := hashFile(snap)
	if err != nil {
		return nil, err
	}
	files[migrateDBName] = dbHash

	var keyPath string
	if key := SubTokenKey(d); len(key) == 32 {
		keyPath = filepath.Join(tmp, migrateSubKeyName)
		if err := os.WriteFile(keyPath, key, 0o600); err != nil {
			return nil, err
		}
		keyHash, err := hashFile(keyPath)
		if err != nil {
			return nil, err
		}
		files[migrateSubKeyName] = keyHash
	}

	man := &MigrateManifest{
		Format:       MigrateFormatV1,
		CreatedAt:    time.Now().Unix(),
		PanelVersion: strings.TrimSpace(panelVersion),
		Users:        users,
		Nodes:        nodes,
		Rules:        rules,
		Files:        files,
	}

	gw := gzip.NewWriter(w)
	tw := tar.NewWriter(gw)

	if err := tarRegular(tw, migrateDBName, snap, files); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return nil, err
	}
	if keyPath != "" {
		if err := tarRegular(tw, migrateSubKeyName, keyPath, files); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return nil, err
		}
	}
	if err := tarTree(tw, brandDir, migrateBrandDir, files); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return nil, err
	}
	if err := tarTree(tw, docsDir, migrateDocsDir, files); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return nil, err
	}

	man.Files = files
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return nil, err
	}
	if err := tarBytes(tw, migrateManifestName, raw); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return nil, err
	}
	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return man, nil
}

func tarRegular(tw *tar.Writer, name, src string, files map[string]string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	h, err := tar.FileInfoHeader(st, "")
	if err != nil {
		return err
	}
	h.Name = name
	h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(tw, f)
	if files != nil {
		sum, herr := hashFile(src)
		if herr != nil {
			return herr
		}
		files[name] = sum
	}
	return err
}

func tarBytes(tw *tar.Writer, name string, body []byte) error {
	h := &tar.Header{
		Name:     name,
		Mode:     0600,
		Size:     int64(len(body)),
		ModTime:  time.Now(),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	_, err := tw.Write(body)
	return err
}

func tarTree(tw *tar.Writer, srcDir, prefix string, files map[string]string) error {
	srcDir = strings.TrimSpace(srcDir)
	if srcDir == "" {
		return nil
	}
	st, err := os.Stat(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", srcDir)
	}
	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := prefix + "/" + filepath.ToSlash(rel)
		if info.IsDir() {
			h, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			h.Name = name + "/"
			h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
			return tw.WriteHeader(h)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return tarRegular(tw, name, path, files)
	})
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ExtractMigrateArchive unpacks a migrate tarball into destDir (created empty).
// It verifies format, file hashes, that panel.db opens, and that the dump is not
// from a newer panel than this binary.
// ExtractMigrateArchive extracts a plain (legacy) archive. Sealed
// archives need ExtractMigrateArchiveWithPassphrase.
func ExtractMigrateArchive(r io.Reader, destDir string) (*MigrateManifest, error) {
	return ExtractMigrateArchiveWithPassphrase(r, destDir, "")
}

// ExtractMigrateArchiveWithPassphrase extracts an archive, opening it
// with the passphrase first when it is sealed (audit B3). Plain legacy
// archives ignore the passphrase.
func ExtractMigrateArchiveWithPassphrase(r io.Reader, destDir string, passphrase string) (*MigrateManifest, error) {
	return ExtractMigrateArchiveWithVersion(r, destDir, passphrase, "")
}

// ExtractMigrateArchiveWithVersion is ExtractMigrateArchiveWithPassphrase
// plus a panel-version compatibility check (audit B-S5) when
// currentVersion is non-empty. Extraction streams (audit B-7): a plain
// archive is never fully buffered; only a sealed archive is read whole,
// because AES-GCM opening inherently needs the full ciphertext. Any
// failure removes destDir so a rejected package leaves no half package
// behind (audit B-S3).
func ExtractMigrateArchiveWithVersion(r io.Reader, destDir string, passphrase, currentVersion string) (man *MigrateManifest, err error) {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(destDir)
		}
	}()

	br := bufio.NewReader(r)
	var src io.Reader = br
	if magic, perr := br.Peek(len(migrateEncMagic)); perr == nil && IsEncryptedMigrateArchive(magic) {
		pkg, rerr := io.ReadAll(io.LimitReader(br, (1<<30)+64<<20))
		if rerr != nil {
			return nil, rerr
		}
		plain, oerr := OpenMigrateArchive(pkg, passphrase)
		if oerr != nil {
			return nil, oerr
		}
		src = bytes.NewReader(plain)
	}
	gr, err := gzip.NewReader(src)
	if err != nil {
		return nil, fmt.Errorf("不是有效的搬家包（gzip）")
	}
	defer gr.Close()
	tr := tar.NewReader(gr)

	var written int64
	var entries int
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("搬家包损坏: %w", err)
		}
		entries++
		if entries > MaxExtractEntries {
			return nil, fmt.Errorf("搬家包文件条目过多（上限 %d）", MaxExtractEntries)
		}
		name := sanitizeTarName(h.Name)
		if name == "" {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(name))
		if !strings.HasPrefix(target, destDir+string(os.PathSeparator)) && target != destDir {
			return nil, fmt.Errorf("搬家包路径非法: %s", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			if h.Size < 0 {
				return nil, fmt.Errorf("搬家包文件大小非法")
			}
			if written+h.Size > MaxExtractBytes {
				return nil, fmt.Errorf("搬家包过大")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			// Hash while streaming to disk (audit B-S3): the hash is
			// verified against the manifest below and any mismatch
			// discards the whole extract via the deferred cleanup.
			sum := sha256.New()
			n, copyErr := io.Copy(io.MultiWriter(f, sum), io.LimitReader(tr, h.Size+1))
			_ = f.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if n != h.Size {
				return nil, fmt.Errorf("搬家包文件 %s 长度不符", name)
			}
			written += n
			got[name] = hex.EncodeToString(sum.Sum(nil))
		default:
			// skip other types
		}
	}

	manPath := filepath.Join(destDir, migrateManifestName)
	raw, err := os.ReadFile(manPath)
	if err != nil {
		return nil, fmt.Errorf("搬家包缺少 manifest.json")
	}
	var m MigrateManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("manifest.json 无法解析")
	}
	if m.Format != MigrateFormatV1 {
		return nil, fmt.Errorf("不支持的搬家包格式 %q", m.Format)
	}
	// Audit B-S5: the package version must not be newer than this panel.
	if cv := strings.TrimSpace(currentVersion); cv != "" && cv != "dev" &&
		m.PanelVersion != "" && comparePanelVersion(m.PanelVersion, cv) > 0 {
		return nil, fmt.Errorf("搬家包来自更新的面板版本 %s（本机 %s），请先升级本机再导入", m.PanelVersion, cv)
	}
	dbPath := filepath.Join(destDir, migrateDBName)
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("搬家包缺少 panel.db")
	}
	for name, want := range m.Files {
		if name == migrateManifestName {
			continue
		}
		have, ok := got[name]
		if !ok || !strings.EqualFold(have, want) {
			return nil, fmt.Errorf("搬家包校验失败: %s", name)
		}
	}
	// Audit B-9: reverse check — a file the manifest does not list must
	// not ride along into the data directory.
	for name := range got {
		if name == migrateManifestName {
			continue
		}
		if _, ok := m.Files[name]; !ok {
			return nil, fmt.Errorf("搬家包含清单外文件: %s", name)
		}
	}

	if err := rejectNewerDump(dbPath); err != nil {
		return nil, err
	}

	opened, err := Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("搬家包数据库无法打开: %w", err)
	}
	users, uerr := CountUsers(opened)
	// Audit B-S5: node/rule counts are re-counted from the package DB,
	// never trusted from the manifest's self-reported numbers.
	nodes, nerr := CountNodes(opened)
	rules, rerr := CountRules(opened)
	_, _ = opened.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	_ = opened.Close()
	if uerr != nil {
		return nil, uerr
	}
	if nerr != nil {
		return nil, nerr
	}
	if rerr != nil {
		return nil, rerr
	}
	if users < 1 {
		return nil, fmt.Errorf("搬家包里没有用户，拒绝导入")
	}
	m.Users, m.Nodes, m.Rules = users, nodes, rules
	return &m, nil
}

// comparePanelVersion compares dotted version tags ("v0.26.2"); it
// returns -1/0/1 like strings.Compare on the numeric parts.
func comparePanelVersion(a, b string) int {
	pa, pb := parsePanelVersion(a), parsePanelVersion(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func parsePanelVersion(v string) [3]int {
	var out [3]int
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	for i, p := range strings.Split(v, ".") {
		if i >= 3 {
			break
		}
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

func sanitizeTarName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	name = strings.TrimPrefix(name, "./")
	name = strings.TrimPrefix(name, "/")
	if name == "" || strings.Contains(name, "..") {
		return ""
	}
	return name
}

func migrationSeq(name string) int {
	name = strings.TrimSpace(name)
	i := strings.IndexByte(name, '_')
	if i <= 0 {
		return 0
	}
	n, err := strconv.Atoi(name[:i])
	if err != nil {
		return 0
	}
	return n
}

func rejectNewerDump(dbPath string) error {
	bundled, err := BundledMigrationNames()
	if err != nil {
		return err
	}
	maxKnown := 0
	for _, n := range bundled {
		if s := migrationSeq(n); s > maxKnown {
			maxKnown = s
		}
	}
	d, err := sql.Open("sqlite", dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("打开搬家包数据库: %w", err)
	}
	defer d.Close()
	rows, err := d.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("搬家包不是面板数据库")
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return err
		}
		if s := migrationSeq(v); s > maxKnown {
			return fmt.Errorf("搬家包来自更新的面板（含迁移 %s），请先把本机升到对应版本再导入", v)
		}
	}
	return rows.Err()
}

// DataDirFromDBPath is /var/lib/nft when db is /var/lib/nft/panel.db.
func DataDirFromDBPath(dbPath string) string {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" || dbPath == ":memory:" {
		return ""
	}
	return filepath.Dir(dbPath)
}

func IncomingDir(dataDir string) string {
	return filepath.Join(dataDir, MigrateIncomingDir)
}

func ReadyMarker(dataDir string) string {
	return filepath.Join(IncomingDir(dataDir), MigrateReadyName)
}

// StageIncoming copies a validated extract dir into <dataDir>/migrate-incoming
// and writes the ready marker. The next panel start applies it.
func StageIncoming(dataDir, extractDir string) error {
	stageMu.Lock()
	defer stageMu.Unlock()
	return stageIncomingLocked(dataDir, extractDir)
}

func stageIncomingLocked(dataDir, extractDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("数据目录未知")
	}
	inc := IncomingDir(dataDir)
	_ = os.RemoveAll(inc)
	if err := os.MkdirAll(inc, 0o700); err != nil {
		return err
	}
	// Audit B-3: every copy is checked. A failed key/brand/docs copy
	// aborts the stage and removes the partial snapshot instead of
	// writing ready over an incomplete package.
	fail := func(err error) error {
		_ = os.RemoveAll(inc)
		return err
	}
	if err := copyFile(filepath.Join(extractDir, migrateDBName), filepath.Join(inc, migrateDBName)); err != nil {
		return fail(err)
	}
	keySrc := filepath.Join(extractDir, migrateSubKeyName)
	if _, err := os.Stat(keySrc); err == nil {
		if err := copyFile(keySrc, filepath.Join(inc, migrateSubKeyName)); err != nil {
			return fail(fmt.Errorf("暂存订阅密钥失败: %w", err))
		}
	} else if !os.IsNotExist(err) {
		return fail(err)
	}
	if err := copyDirIfExists(filepath.Join(extractDir, migrateBrandDir), filepath.Join(inc, migrateBrandDir)); err != nil {
		return fail(fmt.Errorf("暂存 Logo 目录失败: %w", err))
	}
	if err := copyDirIfExists(filepath.Join(extractDir, migrateDocsDir), filepath.Join(inc, migrateDocsDir)); err != nil {
		return fail(fmt.Errorf("暂存文档资源失败: %w", err))
	}
	if err := writeFileSync(filepath.Join(inc, MigrateReadyName), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return fail(err)
	}
	return syncDir(inc)
}

// CancelStagedMigrate drops a staged-but-unapplied snapshot (audit
// B-8's cancel entry point). It reports whether anything was staged. A
// snapshot whose apply already started is left alone: Apply's resume
// path owns it.
func CancelStagedMigrate(dataDir string) (bool, error) {
	stageMu.Lock()
	defer stageMu.Unlock()
	inc := IncomingDir(dataDir)
	if _, err := os.Stat(filepath.Join(inc, MigrateReadyName)); err != nil {
		return false, nil
	}
	if readApplyProgress(inc) != "" {
		return false, fmt.Errorf("暂存快照已开始套用，无法取消")
	}
	if err := os.RemoveAll(inc); err != nil {
		return false, err
	}
	return true, nil
}

// ApplyStagedMigrate swaps a staged incoming snapshot over the live data dir.
// Call before opening the live DB (process start). No-op if no ready marker.
//
// Audit B-1: each completed step is recorded in an apply-progress file
// inside the incoming dir. A crash mid-apply therefore resumes (or
// finishes) on the next start instead of erroring on the already-moved
// panel.db and Fatalf-looping the panel. Every step is idempotent, so
// re-running a completed step is harmless. Audit B-8: a ready marker
// older than StagedMigrateMaxAge (and never started) is stale — it is
// dropped with a warning, never silently applied.
func ApplyStagedMigrate(dbPath string) error {
	stageMu.Lock()
	defer stageMu.Unlock()
	dataDir := DataDirFromDBPath(dbPath)
	if dataDir == "" {
		return nil
	}
	inc := IncomingDir(dataDir)
	ready := filepath.Join(inc, MigrateReadyName)
	readyRaw, err := os.ReadFile(ready)
	if err != nil {
		return nil
	}
	progress := readApplyProgress(inc)
	if progress == "" {
		stagedAt, perr := time.Parse(time.RFC3339, strings.TrimSpace(string(readyRaw)))
		if perr != nil || time.Since(stagedAt) > StagedMigrateMaxAge {
			log.Printf("migrate: dropping stale staged snapshot in %s (ready=%q)", inc, strings.TrimSpace(string(readyRaw)))
			_ = os.RemoveAll(inc)
			return nil
		}
	}

	srcDB := filepath.Join(inc, migrateDBName)
	_, srcDBErr := os.Stat(srcDB)
	dbDone := applyStageReached(progress, applyStageDB)
	if srcDBErr != nil && !dbDone {
		return fmt.Errorf("待导入快照缺少 panel.db")
	}

	if !applyStageReached(progress, applyStageBackup) {
		bakDir := filepath.Join(dataDir, "backups")
		// Audit B-11: the pre-migrate backup holds a full credential
		// copy — owner-only directory and file.
		if err := ensureDir(bakDir); err != nil {
			return err
		}
		_ = os.Chmod(bakDir, 0o700)
		stamp := time.Now().Format("20060102-150405")
		if _, err := os.Stat(dbPath); err == nil {
			bak := filepath.Join(bakDir, "panel-pre-migrate-"+stamp+".db")
			if err := snapshotLiveDB(dbPath, bak); err != nil {
				return fmt.Errorf("备份当前数据库失败: %w", err)
			}
			_ = os.Chmod(bak, 0o600)
		}
		if err := writeApplyProgress(inc, applyStageBackup); err != nil {
			return err
		}
		progress = applyStageBackup
	}

	if !dbDone {
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
		if err := replaceFile(srcDB, dbPath); err != nil {
			return fmt.Errorf("替换数据库失败: %w", err)
		}
		if err := syncFile(dbPath); err != nil {
			return fmt.Errorf("同步数据库失败: %w", err)
		}
		_ = syncDir(dataDir)
		if err := writeApplyProgress(inc, applyStageDB); err != nil {
			return err
		}
		progress = applyStageDB
	}
	if !applyStageReached(progress, applyStageKey) {
		srcKey := filepath.Join(inc, migrateSubKeyName)
		if _, err := os.Stat(srcKey); err == nil {
			if err := replaceFile(srcKey, filepath.Join(dataDir, migrateSubKeyName)); err != nil {
				return fmt.Errorf("替换订阅密钥失败: %w", err)
			}
			_ = syncDir(dataDir)
		}
		if err := writeApplyProgress(inc, applyStageKey); err != nil {
			return err
		}
		progress = applyStageKey
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	if !applyStageReached(progress, applyStageBrand) {
		if err := replaceDirIfPresent(filepath.Join(inc, migrateBrandDir), filepath.Join(dataDir, migrateBrandDir)); err != nil {
			return fmt.Errorf("替换 Logo 目录失败: %w", err)
		}
		if err := writeApplyProgress(inc, applyStageBrand); err != nil {
			return err
		}
		progress = applyStageBrand
	}
	if !applyStageReached(progress, applyStageDocs) {
		if err := replaceDirIfPresent(filepath.Join(inc, migrateDocsDir), filepath.Join(dataDir, migrateDocsDir)); err != nil {
			return fmt.Errorf("替换文档资源失败: %w", err)
		}
		if err := writeApplyProgress(inc, applyStageDocs); err != nil {
			return err
		}
	}
	return os.RemoveAll(inc)
}

// walCheckpointTruncate runs a TRUNCATE checkpoint and reports failure
// (audit B-S1): a busy or errored checkpoint means the WAL tail is not
// in the main file, so a snapshot taken now would silently lose it.
func walCheckpointTruncate(d *sql.DB) error {
	var busy, logFrames, checkpointed int
	if err := d.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 {
		return fmt.Errorf("wal_checkpoint busy (log=%d checkpointed=%d)", logFrames, checkpointed)
	}
	return nil
}

func snapshotLiveDB(src, dest string) error {
	d, err := sql.Open("sqlite", src+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer d.Close()
	// Audit B-S1: no silent fallback to a bare file copy — if the
	// checkpoint or the VACUUM snapshot fails, the backup fails loudly
	// instead of producing a copy that is missing its WAL tail.
	if err := walCheckpointTruncate(d); err != nil {
		return fmt.Errorf("checkpoint 当前数据库失败: %w", err)
	}
	return Backup(d, dest)
}

func replaceFile(src, dest string) error {
	if err := os.Rename(src, dest); err == nil {
		return syncDir(filepath.Dir(dest))
	}
	if err := copyFile(src, dest); err != nil {
		return err
	}
	return os.Remove(src)
}

func replaceDirIfPresent(src, dest string) error {
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	bak := dest + ".pre-migrate"
	_ = os.RemoveAll(bak)
	if _, err := os.Stat(dest); err == nil {
		if err := os.Rename(dest, bak); err != nil {
			if err := copyDir(dest, bak); err != nil {
				return err
			}
			if err := os.RemoveAll(dest); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(src, dest); err != nil {
		if err := copyDir(src, dest); err != nil {
			if _, berr := os.Stat(bak); berr == nil {
				_ = os.Rename(bak, dest)
			}
			return err
		}
		_ = os.RemoveAll(src)
	}
	_ = os.RemoveAll(bak)
	return nil
}

func copyDirIfExists(src, dest string) error {
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return copyDir(src, dest)
}

func copyDir(src, dest string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dest, rel)
		if info.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFile(path, out)
	})
}

func copyFile(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dest + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	// Audit B-S2: fsync the temp file before the rename and the parent
	// directory after it, so a power loss cannot resurrect a torn copy.
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if syncErr != nil {
		_ = os.Remove(tmp)
		return syncErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(dest))
}
