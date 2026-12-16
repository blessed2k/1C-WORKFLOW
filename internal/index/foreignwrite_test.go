package index

import (
	"context"
	"testing"
	"time"

	"github.com/blessed2k/1C-WORKFLOW/internal/domain"
	"github.com/blessed2k/1C-WORKFLOW/internal/store"
)

// Индекс одного проекта открывают несколько процессов: сервер каждой сессии и
// отдельный процесс, которым индекс догоняют по расписанию. Тесты этого файла
// моделируют их двумя открытиями одного каталога индекса и идут мимо шва
// internal/app: резидентный корпус снаружи сервиса не наблюдаем.

// checkEveryCall: исход обхода диска не переживает вызов, каждый
// CachedFreshness обходит диск заново.
var checkEveryCall = Config{FreshnessTTL: time.Nanosecond, FreshnessMaxAge: time.Nanosecond}

// openStoreAt: ещё одно открытие каталога индекса, как у другого процесса.
func openStoreAt(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(dir, store.Options{ProjectID: "proj", StateDirName: testStateDir})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

const extModuleEdited = `
Процедура Проверить() Экспорт
	// правка
КонецПроцедуры
`

func filesChangedBy(res Result) map[domain.ComponentID]int {
	out := make(map[domain.ComponentID]int, len(res.Components))
	for _, c := range res.Components {
		out[c.Component] = c.FilesChanged
	}
	return out
}

// TestForeignReindexRefreshesFreshness: индекс обновил другой процесс. Сервис,
// который открыл индекс раньше, обязан увидеть, что расхождений с диском
// больше нет, без перезапуска. До правки он сравнивал диск с корпусом в своей
// памяти, чужой записи в нём не было, и признак stale держался до конца жизни
// процесса.
func TestForeignReindexRefreshesFreshness(t *testing.T) {
	cases := []struct {
		name    string
		restart bool // корпус сервиса восстановлен из индекса, а не наполнен своим прогоном
	}{
		{"корпус восстановлен из индекса", true},
		{"корпус наполнен своим прогоном", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			m, extModulePath := twoComponentManifest(t)

			stA := openStoreAt(t, dir)
			svcA := NewService(stA, "proj", m, nil, checkEveryCall)
			t.Cleanup(func() { svcA.Close() })
			if _, err := svcA.Reindex(ctx, ModeFull, ""); err != nil {
				t.Fatalf("Reindex(full): %v", err)
			}
			if tc.restart {
				svcA = restartService(t, stA, svcA, m, checkEveryCall)
			}
			if f, err := svcA.CachedFreshness(ctx); err != nil || !f.Fresh {
				t.Fatalf("до правки: Freshness = %+v, err = %v; want свежий", f, err)
			}

			// Второй процесс открывает индекс после полной сборки и берёт
			// текущую эпоху.
			stB := openStoreAt(t, dir)
			svcB := NewService(stB, "proj", m, nil, Config{})
			t.Cleanup(func() { svcB.Close() })

			mustWrite(t, extModulePath, extModuleEdited)
			touchFuture(t, extModulePath)
			f, err := svcA.CachedFreshness(ctx)
			if err != nil {
				t.Fatalf("CachedFreshness после правки: %v", err)
			}
			if f.Fresh || f.ChangedFiles != 1 {
				t.Fatalf("после правки на диске: Freshness = %+v; want stale, 1 файл", f)
			}

			res, err := svcB.Reindex(ctx, ModeIncremental, "")
			if err != nil {
				t.Fatalf("Reindex(incremental) вторым процессом: %v", err)
			}
			if got := filesChangedBy(res); got["cfg"] != 0 || got["ext"] != 1 {
				t.Fatalf("второй процесс переопубликовал %v, want cfg=0 ext=1", got)
			}

			f, err = svcA.CachedFreshness(ctx)
			if err != nil {
				t.Fatalf("CachedFreshness после чужого обновления: %v", err)
			}
			if !f.Fresh {
				t.Errorf("после обновления индекса другим процессом: stale, изменённых файлов %d; want свежий", f.ChangedFiles)
			}

			// Свой прогон после чужого ничего не переопубликовывает: правка уже
			// в индексе.
			res, err = svcA.Reindex(ctx, ModeIncremental, "")
			if err != nil {
				t.Fatalf("Reindex(incremental) первым процессом: %v", err)
			}
			if got := filesChangedBy(res); got["cfg"] != 0 || got["ext"] != 0 {
				t.Errorf("первый процесс переопубликовал %v, want cfg=0 ext=0", got)
			}
		})
	}
}

// TestOwnReindexKeepsResidentCorpus: своя запись корпус не обесценивает.
// Поколение после прогона сервис знает точно, и следующая сверка с индексом
// не сбрасывает разобранные факты: иначе каждый инкремент того же процесса
// шёл бы как первый после перезапуска.
func TestOwnReindexKeepsResidentCorpus(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	m, extModulePath := twoComponentManifest(t)

	svc := NewService(st, "proj", m, nil, Config{})
	t.Cleanup(func() { svc.Close() })
	if _, err := svc.Reindex(ctx, ModeFull, ""); err != nil {
		t.Fatalf("Reindex(full): %v", err)
	}
	mustWrite(t, extModulePath, extModuleEdited)
	touchFuture(t, extModulePath)
	if _, err := svc.Reindex(ctx, ModeIncremental, ""); err != nil {
		t.Fatalf("Reindex(incremental): %v", err)
	}
	if changed, err := svc.precheckChangedCount(ctx); err != nil || changed != 0 {
		t.Fatalf("precheckChangedCount = %d, err = %v; want 0", changed, err)
	}

	for _, id := range []domain.ComponentID{"cfg", "ext"} {
		files := svc.corpusFor(id).files
		if len(files) == 0 {
			t.Errorf("%s: корпус пуст после своих прогонов", id)
		}
		for rel, rec := range files {
			if rec.hydrated {
				t.Errorf("%s/%s: запись восстановлена из индекса, хотя писал только этот процесс", id, rel)
			}
		}
	}
}

// TestForeignWriteBetweenSyncAndTransaction: другой процесс записал в индекс
// после того, как сервис сверил корпус, но до его write-транзакции. Прогон
// обязан это заметить под блокировкой писателя и начать заново с корпусом из
// свежего индекса, а не публиковать по устаревшему: файл, уже опубликованный
// другим процессом, второй раз не переопубликуется.
func TestForeignWriteBetweenSyncAndTransaction(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m, extModulePath := twoComponentManifest(t)

	stA := openStoreAt(t, dir)
	svcA := NewService(stA, "proj", m, nil, Config{})
	t.Cleanup(func() { svcA.Close() })
	if _, err := svcA.Reindex(ctx, ModeFull, ""); err != nil {
		t.Fatalf("Reindex(full): %v", err)
	}
	stB := openStoreAt(t, dir)
	svcB := NewService(stB, "proj", m, nil, Config{})
	t.Cleanup(func() { svcB.Close() })

	mustWrite(t, extModulePath, extModuleEdited)
	touchFuture(t, extModulePath)

	attempts := 0
	svcA.beforeWrite = func() {
		if attempts++; attempts > 1 {
			return
		}
		res, err := svcB.Reindex(ctx, ModeIncremental, "")
		if err != nil {
			t.Errorf("Reindex(incremental) вторым процессом: %v", err)
			return
		}
		if got := filesChangedBy(res); got["ext"] != 1 {
			t.Errorf("второй процесс переопубликовал %v, want ext=1", got)
		}
	}

	res, err := svcA.Reindex(ctx, ModeIncremental, "")
	if err != nil {
		t.Fatalf("Reindex(incremental) первым процессом: %v", err)
	}
	if attempts != 2 {
		t.Errorf("попыток записи %d, want 2: первая обязана отступить перед чужой записью", attempts)
	}
	if got := filesChangedBy(res); got["cfg"] != 0 || got["ext"] != 0 {
		t.Errorf("первый процесс переопубликовал %v, want cfg=0 ext=0", got)
	}
	if changed, err := svcA.precheckChangedCount(ctx); err != nil || changed != 0 {
		t.Errorf("precheckChangedCount = %d, err = %v; want 0", changed, err)
	}
}
