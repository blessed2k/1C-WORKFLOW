package index

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/blessed2k/1C-WORKFLOW/internal/store"
)

// TestParsePoolPacksBlob: пул разбора отдаёт образ файла уже захэшированным
// и сжатым (шаг 1 issue #3), прямо писателю, и хэш записи корпуса совпадает с хэшем образа:
// fingerprint и адресация blob обязаны ссылаться на одно число. Писатель
// кладёт такой образ без повторного SHA и deflate, а читатель получает
// байт-в-байт исходный файл.
func TestParsePoolPacksBlob(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		"CommonModules/Утилиты/Ext/Module.bsl": []byte("Функция Помощь() Экспорт\n\tВозврат 1;\nКонецФункции\n"),
		"Пусто.bsl": {},
	}
	var tasks []parseTask
	for rel, data := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, parseTask{relPath: rel, absRoot: dir})
	}

	// Образы уходят писателю прямо из пула: store принимает их в той же
	// транзакции, куда потом лягут записи файлов.
	st := openTestStore(t)
	if err := st.Write(context.Background(), func(tx *store.WriteTx) error {
		var hashes []string
		results, err := runParsePool(context.Background(), 2, tasks, func(b store.PreparedBlob) error {
			h, err := tx.PutPreparedBlob(b)
			hashes = append(hashes, h)
			return err
		})
		if err != nil {
			return err
		}
		if len(results) != len(files) || len(hashes) != len(files) {
			t.Fatalf("результатов %d, образов %d, ожидалось %d", len(results), len(hashes), len(files))
		}
		for _, r := range results {
			if r.blob.Hash() != "" {
				t.Errorf("%s: образ остался в результате после приёмника", r.rec.relPath)
			}
			data := files[r.rec.relPath]
			want := store.HashContent(data)
			if r.rec.contentHash != want {
				t.Errorf("%s: contentHash записи %q, ожидался %q", r.rec.relPath, r.rec.contentHash, want)
			}
			got, err := tx.Blob(want)
			if err != nil {
				return err
			}
			if !bytes.Equal(got, data) {
				t.Errorf("%s: образ из store не совпал с файлом", r.rec.relPath)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("запись образов: %v", err)
	}

	// Без приёмника образ приезжает в результате, с тем же хэшем.
	results, err := runParsePool(context.Background(), 2, tasks, nil)
	if err != nil {
		t.Fatalf("runParsePool без приёмника: %v", err)
	}
	for _, r := range results {
		if r.blob.Hash() != r.rec.contentHash {
			t.Errorf("%s: хэш образа %q, записи %q", r.rec.relPath, r.blob.Hash(), r.rec.contentHash)
		}
	}
}

// TestParsePoolKnownHashAndUnsafePath: два правила пула из ADR-040. Файл,
// содержимое которого совпало с уже лежащим в индексе (knownHash), разобран,
// но образ для blob не готовится. Путь, не прошедший workspace.SafeJoin, не
// читается и результата не даёт.
func TestParsePoolKnownHashAndUnsafePath(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "Снаружи.bsl")
	body := []byte("Процедура Тест() Экспорт\nКонецПроцедуры\n")
	for _, abs := range []string{filepath.Join(dir, "Прежний.bsl"), filepath.Join(dir, "Новый.bsl"), outside} {
		if err := os.WriteFile(abs, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	escape, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		task     parseTask
		wantRec  bool
		wantBlob bool
	}{
		{"содержимое совпало с индексом", parseTask{relPath: "Прежний.bsl", absRoot: dir, knownHash: store.HashContent(body)}, true, false},
		{"в индексе другое содержимое", parseTask{relPath: "Новый.bsl", absRoot: dir, knownHash: store.HashContent([]byte("прежнее"))}, true, true},
		{"нового файла в индексе нет", parseTask{relPath: "Новый.bsl", absRoot: dir}, true, true},
		{"путь выходит за корень", parseTask{relPath: filepath.ToSlash(escape), absRoot: dir}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results, err := runParsePool(context.Background(), 2, []parseTask{tc.task}, nil)
			if err != nil {
				t.Fatalf("runParsePool: %v", err)
			}
			if got := len(results) == 1; got != tc.wantRec {
				t.Fatalf("результатов %d, запись ожидалась: %v", len(results), tc.wantRec)
			}
			if !tc.wantRec {
				return
			}
			r := results[0]
			if r.rec.contentHash != store.HashContent(body) || r.rec.bslModule == nil {
				t.Errorf("запись не разобрана: contentHash=%q bslModule=%v", r.rec.contentHash, r.rec.bslModule != nil)
			}
			if got := r.blob.Hash() != ""; got != tc.wantBlob {
				t.Errorf("образ для blob: %v, ожидалось %v", got, tc.wantBlob)
			}
		})
	}
}
