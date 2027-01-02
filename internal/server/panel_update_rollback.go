package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Panel self-update rollback (audit D5). The builtin upgrade path used
// to overwrite the running binary with no way back: a new build that
// could not start meant manual rescue. Now replaceExecutable first
// keeps the old binary at <exe>.prev and runBuiltinPanelUpgrade records
// a pending file; every panel start counts an attempt, and
// MarkPanelUpdateHealthy — called by main once the new binary has a
// bound listener — clears the pending file and the .prev. If the third
// start still has a pending file, the update never became healthy:
// CheckPanelUpdateRollback restores .prev over the executable and the
// caller re-execs into it.

const (
	panelUpdatePendingName = "panel-update-pending.json"
	panelUpdateAttemptMax  = 3
	panelPrevSuffix        = ".prev"
)

type panelUpdatePending struct {
	Exe      string `json:"exe"`
	Prev     string `json:"prev"`
	Target   string `json:"target"`
	Attempts int    `json:"attempts"`
}

// panelUpdateExeFn locates the running panel executable. Tests point
// it at a temp file.
var panelUpdateExeFn = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && resolved != "" {
		exe = resolved
	}
	return exe, nil
}

func panelUpdatePendingPath() string {
	return filepath.Join(panelUpdateDir, panelUpdatePendingName)
}

func readPanelUpdatePending() (*panelUpdatePending, error) {
	b, err := os.ReadFile(panelUpdatePendingPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var p panelUpdatePending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if p.Exe == "" || p.Prev == "" {
		return nil, nil
	}
	return &p, nil
}

func writePanelUpdatePending(p panelUpdatePending) error {
	if err := os.MkdirAll(panelUpdateDir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := panelUpdatePendingPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, panelUpdatePendingPath())
}

// preservePanelPrev copies the current executable to <exe>.prev before
// it is replaced (audit D5).
func preservePanelPrev(dest string) error {
	if _, err := os.Stat(dest); err != nil {
		return nil // nothing to preserve (fresh install path)
	}
	prev := dest + panelPrevSuffix
	tmp := prev + ".tmp"
	data, err := os.ReadFile(dest)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, prev); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(dest)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// recordPanelUpdatePending arms the rollback watch after a successful
// binary replacement. Without a .prev there is nothing to roll back to,
// so it stays disarmed.
func recordPanelUpdatePending(exe, target string) error {
	prev := exe + panelPrevSuffix
	if _, err := os.Stat(prev); err != nil {
		return nil
	}
	return writePanelUpdatePending(panelUpdatePending{Exe: exe, Prev: prev, Target: target})
}

// CheckPanelUpdateRollback runs at panel start, before serving. It
// counts this start against a pending self-update; on the third
// unhealthy start it restores the .prev binary and reports true so the
// caller can re-exec into it.
func CheckPanelUpdateRollback() (bool, error) {
	p, err := readPanelUpdatePending()
	if err != nil || p == nil {
		return false, err
	}
	p.Attempts++
	if p.Attempts < panelUpdateAttemptMax {
		if err := writePanelUpdatePending(*p); err != nil {
			return false, err
		}
		return false, nil
	}
	data, err := os.ReadFile(p.Prev)
	if err != nil {
		return false, fmt.Errorf("读取回滚备份 %s: %w", p.Prev, err)
	}
	tmp := p.Exe + ".rollback-tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return false, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, p.Exe); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	_ = os.Remove(panelUpdatePendingPath())
	_ = os.Remove(p.Prev)
	st := readPanelUpdateStatus()
	st.State = "error"
	st.Target = p.Target
	st.Error = "新版面板多次启动未通过健康检查，已自动回滚到上一版"
	st.FinishedAt = time.Now().Unix()
	_ = writePanelUpdateStatus(st)
	return true, nil
}

// MarkPanelUpdateHealthy clears the pending self-update watch and the
// .prev binary. main calls it once the new binary actually serves.
func MarkPanelUpdateHealthy() {
	p, err := readPanelUpdatePending()
	if err != nil || p == nil {
		return
	}
	_ = os.Remove(panelUpdatePendingPath())
	_ = os.Remove(p.Prev)
}
