package backup

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// Schlüssel sichern (seit 0.3.0): Module verschlüsseln Passwörter und Zugangsdaten
// mit Hauptschlüsseln in Dateien außerhalb der Datenbank (Standard data/keys/*.key).
// Ohne diese Dateien ist eine Datenbanksicherung für die verschlüsselten Werte
// wertlos – sie gehören aber nicht neben die Snapshots, sonst hebt die Sicherung die
// Trennung von Schlüssel und Daten wieder auf. Darum ein eigenes Ziel:
//
//   - Schlüsselverzeichnis (keys_source): Quelle, jede Datei darin wird gesichert.
//   - Ziel für die Schlüssel (keys_directory): nicht im Verzeichnis der Snapshots.
//     Leer = keine Schlüsselsicherung – das Dashboard warnt dann.
//   - Kopiert wird nur, was fehlt oder sich unterscheidet; eine abweichende Datei im
//     Ziel wird nie überschrieben, sondern mit Zeitstempel beiseitegelegt.
//   - Geprüft wird jede Minute (Zeitgeber), bei jedem Snapshot und mit
//     „Schlüssel jetzt sichern“.

const defaultKeysSource = "data/keys"

type keyFile struct {
	Name  string
	Saved bool
}

// keyState: Dateien der Quelle und ob sie im Ziel gleich vorliegen.
func keyState(st setting) ([]keyFile, error) {
	src := st.KeysSource
	if src == "" {
		src = defaultKeysSource
	}
	ents, err := os.ReadDir(src)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []keyFile
	for _, e := range ents {
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		kf := keyFile{Name: e.Name()}
		if st.KeysDirectory != "" {
			a, errA := os.ReadFile(filepath.Join(src, e.Name()))
			b, errB := os.ReadFile(filepath.Join(st.KeysDirectory, e.Name()))
			kf.Saved = errA == nil && errB == nil && bytes.Equal(a, b)
		}
		out = append(out, kf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func unsaved(kfs []keyFile) []string {
	var out []string
	for _, k := range kfs {
		if !k.Saved {
			out = append(out, k.Name)
		}
	}
	return out
}

// saveKeys kopiert fehlende bzw. geänderte Schlüsseldateien ins Ziel und vermerkt das
// Ergebnis (keys_saved_at, keys_message). Ohne Ziel: nichts (das Dashboard warnt).
func (p *Plugin) saveKeys(ctx context.Context, st setting) (string, error) {
	p.keyMu.Lock()
	defer p.keyMu.Unlock()
	if st.KeysDirectory == "" {
		return "Kein Ziel für die Schlüssel eingetragen – Schlüssel werden nicht gesichert", nil
	}
	kfs, err := keyState(st)
	if err == nil {
		err = os.MkdirAll(st.KeysDirectory, 0o700)
	}
	var copied []string
	stamp := p.now().Format("20060102-150405")
	for _, k := range kfs {
		if err != nil {
			break
		}
		if k.Saved {
			continue
		}
		err = copyKey(filepath.Join(st.KeysSource, k.Name), filepath.Join(st.KeysDirectory, k.Name), stamp)
		if err == nil {
			copied = append(copied, k.Name)
		}
	}
	msg := fmt.Sprintf("%d Schlüssel gesichert", len(kfs))
	if len(copied) > 0 {
		msg += " (neu: " + strings.Join(copied, ", ") + ")"
	}
	if err != nil {
		msg = "Schlüssel nicht gesichert: " + err.Error()
	}
	if len(copied) > 0 || err != nil || st.KeysMessage != msg {
		_, _ = p.pool().ExecContext(ctx, p.q(`UPDATE backup__setting SET keys_saved_at = ?, keys_message = ? WHERE id = ?`),
			ts(p.now()), msg, settingID)
	}
	if len(copied) > 0 {
		p.log(ctx, sdk.LogInfo, "Schlüssel gesichert", map[string]string{"files": strings.Join(copied, ", "), "target": st.KeysDirectory})
	}
	if err != nil {
		p.log(ctx, sdk.LogWarn, "Schlüssel nicht gesichert", map[string]string{"err": err.Error(), "target": st.KeysDirectory})
	}
	return msg, err
}

// copyKey schreibt src nach dst (0600, über eine Zwischendatei); eine abweichende
// Datei im Ziel wird vorher als <name>.<stamp>.alt beiseitegelegt.
func copyKey(src, dst, stamp string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dst); err == nil {
		if err := os.Rename(dst, dst+"."+stamp+".alt"); err != nil {
			return err
		}
	}
	tmp := dst + ".partial"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// checkKeysTarget: Ziel nicht im Verzeichnis der Snapshots und nicht in der Quelle.
func checkKeysTarget(st setting) error {
	if st.KeysDirectory == "" {
		return nil
	}
	target, _ := filepath.Abs(st.KeysDirectory)
	for _, d := range []struct{ dir, what string }{{st.Directory, "im Verzeichnis der Snapshots"}, {st.KeysSource, "im Schlüsselverzeichnis selbst"}} {
		abs, _ := filepath.Abs(d.dir)
		if target == abs || strings.HasPrefix(target, abs+string(filepath.Separator)) {
			return fmt.Errorf("%w: Ziel für die Schlüssel darf nicht %s liegen", sdk.ErrInvalidArgument, d.what)
		}
	}
	return nil
}

// dashboard: Warnung an der Kachel – ungesicherte Schlüssel, fehlgeschlagener Snapshot.
func (p *Plugin) dashboard(ctx context.Context) (sdk.Response, error) {
	st, err := p.loadSetting(ctx)
	if err != nil {
		return sdk.Response{}, err
	}
	var out metamodel.DashboardResponse
	if kfs, err := keyState(st); err == nil {
		if n := len(unsaved(kfs)); n > 0 {
			out.Summary = append(out.Summary, metamodel.DashboardFigure{Label: "Schlüssel ungesichert",
				Count: int64(n), Tone: metamodel.ToneDanger, Object: "BackupSetting"})
		}
	}
	var status sql.NullString
	if err := p.pool().QueryRowContext(ctx, `SELECT status FROM backup__snapshot WHERE status <> 'REMOVED' ORDER BY created_at DESC LIMIT 1`).Scan(&status); err == nil &&
		status.String == statusError {
		out.Summary = append(out.Summary, metamodel.DashboardFigure{Label: "Sicherung fehlgeschlagen",
			Count: 1, Tone: metamodel.ToneDanger, Object: "BackupSnapshot", Query: map[string]string{"status": statusError}})
	}
	return sdk.Response{Payload: out}, nil
}
