package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/blessed2k/1C-WORKFLOW/internal/domain"
	"github.com/blessed2k/1C-WORKFLOW/internal/store"
	"github.com/blessed2k/1C-WORKFLOW/internal/workspace"
)

// Пути файлов базовой фикстуры (writeFixtureComponent) по раскладке выгрузки.
var (
	fixtureCommonModule = workspace.DumpModulePath("CommonModule", "УтилитыОбщие", workspace.ModuleCommon)
	fixtureCommonXML    = workspace.DumpDeclarationPath("CommonModule", "УтилитыОбщие")
	fixtureCatalogXML   = workspace.DumpDeclarationPath("Catalog", "Товары")
	fixtureManager      = workspace.DumpModulePath("Catalog", "Товары", workspace.ModuleManager)
)

// sourceFileIDs: id строк source_file компонента по пути. Переопубликование
// файла удаляет строку и вставляет новую, поэтому прежний id означает, что
// файл и его факты прогон не трогал.
func sourceFileIDs(t *testing.T, st *store.Store, component string, rels ...string) map[string]int64 {
	t.Helper()
	out := make(map[string]int64, len(rels))
	err := st.Read(context.Background(), func(tx *store.ReadTx) error {
		for _, rel := range rels {
			id, ok, err := tx.SourceFileID(component, rel)
			if err != nil {
				return err
			}
			if !ok {
				t.Errorf("source_file %s/%s отсутствует в индексе", component, rel)
				continue
			}
			out[rel] = id
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return out
}

// restartService: новый Service над тем же хранилищем, как после перезапуска
// процесса (резидентный корпус пуст и восстановится из индекса).
func restartService(t *testing.T, st *store.Store, old *Service, m workspace.Manifest, cfg Config) *Service {
	t.Helper()
	old.Close()
	svc := NewService(st, "proj", m, nil, cfg)
	t.Cleanup(func() { svc.Close() })
	return svc
}

// TestRestartRepublishesOnlyChangedFile: первый инкремент после перезапуска
// процесса переопубликовывает только изменённый файл. Остальные файлы
// компонента прочитаны (их факты нужны окружению резолвера), но их строки в
// индексе не тронуты. До ADR-040 такой прогон переопубликовывал компонент
// целиком: на крупной конфигурации это десятки минут и гигабайты записи при
// правке одного модуля.
func TestRestartRepublishesOnlyChangedFile(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	m, _ := twoComponentManifest(t)

	svc := NewService(st, "proj", m, nil, Config{})
	if _, err := svc.Reindex(ctx, ModeFull, ""); err != nil {
		t.Fatalf("Reindex(full): %v", err)
	}
	cfgFiles := []string{fixtureCommonModule, fixtureCommonXML, fixtureCatalogXML, fixtureManager}
	before := sourceFileIDs(t, st, "cfg", cfgFiles...)
	// id строки SQLite выдаёт как «наибольший плюс один» и освободившийся
	// наибольший занимает снова. Строки расширения держат наибольшие id, поэтому
	// любая пересозданная строка конфигурации обязана получить новый id; без
	// этого проверка ниже ничего бы не доказывала.
	extIDs := sourceFileIDs(t, st, "ext", fixtureExtModule, fixtureExtXML)
	for rel, id := range before {
		for extRel, extID := range extIDs {
			if extID < id {
				t.Fatalf("фикстура: id строки ext/%s (%d) меньше id cfg/%s (%d), проверка по id недоказательна", extRel, extID, rel, id)
			}
		}
	}

	restarted := restartService(t, st, svc, m, Config{})
	changed := filepath.Join(m.Components[0].AbsRoot, filepath.FromSlash(fixtureCommonModule))
	const edited = `
Функция Помощь() Экспорт
	Возврат "v2";
КонецФункции
`
	mustWrite(t, changed, edited)
	touchFuture(t, changed)

	res, err := restarted.Reindex(ctx, ModeIncremental, "")
	if err != nil {
		t.Fatalf("Reindex(incremental) после перезапуска: %v", err)
	}
	changedBy := map[domain.ComponentID]int{}
	for _, c := range res.Components {
		changedBy[c.Component] = c.FilesChanged
	}
	if changedBy["cfg"] != 1 || changedBy["ext"] != 0 {
		t.Fatalf("переопубликовано файлов %v, want cfg=1 ext=0", changedBy)
	}

	after := sourceFileIDs(t, st, "cfg", cfgFiles...)
	for _, rel := range cfgFiles {
		same := before[rel] == after[rel]
		if rel == fixtureCommonModule {
			if same {
				t.Errorf("%s: строка source_file прежняя, изменённый файл не переопубликован", rel)
			}
			continue
		}
		if !same {
			t.Errorf("%s: строка source_file пересоздана (%d -> %d), хотя файл не менялся", rel, before[rel], after[rel])
		}
	}
	err = st.Read(ctx, func(tx *store.ReadTx) error {
		rows, err := tx.SourceFilesByComponent("cfg")
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.RelPath == fixtureCommonModule && r.ContentHash != store.HashContent([]byte(edited)) {
				t.Errorf("%s: в индексе осталось прежнее содержимое", r.RelPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	// Корпус после прогона полон: следующий инкремент того же процесса идёт
	// обычным путём.
	corpus := restarted.corpusFor("cfg")
	for rel, rec := range corpus.files {
		if rec.hydrated {
			t.Errorf("%s: запись осталась восстановленной после прогона", rel)
		}
	}
	if len(corpus.resolved[fixtureManager]) == 0 {
		t.Errorf("разрешение ссылок нетронутого модуля %s не восстановлено", fixtureManager)
	}
}

// Пути файлов расширения из twoComponentManifest.
var (
	fixtureExtModule = workspace.DumpModulePath("CommonModule", "Доработки", workspace.ModuleCommon)
	fixtureExtXML    = workspace.DumpDeclarationPath("CommonModule", "Доработки")
)

// twoComponentManifest: конфигурация (базовая фикстура) и расширение с одним
// общим модулем. Второе значение: путь модуля расширения на диске.
func twoComponentManifest(t *testing.T) (workspace.Manifest, string) {
	t.Helper()
	cfgRoot := writeFixtureComponent(t)
	extRoot := t.TempDir()
	extModule := fixtureExtModule
	writeFixtureFiles(t, extRoot, map[string]string{
		fixtureExtXML: `<?xml version="1.0" encoding="UTF-8"?>
<MetaDataObject xmlns="http://v8.1c.ru/8.3/MDClasses" version="2.20">
  <CommonModule uuid="44444444-4444-4444-4444-444444444444">
    <Properties>
      <Name>Доработки</Name>
      <Server>true</Server>
    </Properties>
  </CommonModule>
</MetaDataObject>`,
		extModule: `
Процедура Проверить() Экспорт
КонецПроцедуры
`,
	})
	return workspace.Manifest{
		Version: 1, Project: "proj", Root: cfgRoot,
		Components: []workspace.Component{
			{ID: "cfg", Kind: domain.KindConfiguration, Root: ".", AbsRoot: cfgRoot},
			{ID: "ext", Kind: domain.KindExtension, Root: "../ext", AbsRoot: extRoot, AppliesTo: "cfg", ApplyOrder: 1},
		},
	}, filepath.Join(extRoot, filepath.FromSlash(extModule))
}

// TestReindexSkipsUnchangedComponent: принудительный инкремент не трогает
// компонент, в котором на диске ничего не менялось. Правка модуля расширения
// после перезапуска не читает и не переопубликовывает файлы конфигурации: их
// записи так и остаются восстановленными из индекса (ADR-040).
func TestReindexSkipsUnchangedComponent(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	m, extModulePath := twoComponentManifest(t)

	svc := NewService(st, "proj", m, nil, Config{})
	if _, err := svc.Reindex(ctx, ModeFull, ""); err != nil {
		t.Fatalf("Reindex(full): %v", err)
	}
	cfgFiles := []string{fixtureCommonModule, fixtureCommonXML, fixtureCatalogXML, fixtureManager}
	before := sourceFileIDs(t, st, "cfg", cfgFiles...)

	restarted := restartService(t, st, svc, m, Config{})
	mustWrite(t, extModulePath, `
Процедура Проверить() Экспорт
	// правка
КонецПроцедуры
`)
	touchFuture(t, extModulePath)

	work, err := restarted.precheckWorkload(ctx)
	if err != nil {
		t.Fatalf("precheckWorkload: %v", err)
	}
	// Объём работы: изменённый модуль и второй файл расширения, который
	// прогон дочитает. Четыре файла конфигурации в него не входят.
	if work.changed != 1 || work.pending != 2 {
		t.Errorf("precheckWorkload = %+v, want changed=1 pending=2", work)
	}

	res, err := restarted.Reindex(ctx, ModeIncremental, "")
	if err != nil {
		t.Fatalf("Reindex(incremental): %v", err)
	}
	changedBy := map[domain.ComponentID]int{}
	for _, c := range res.Components {
		changedBy[c.Component] = c.FilesChanged
	}
	if changedBy["cfg"] != 0 || changedBy["ext"] != 1 {
		t.Errorf("переопубликовано файлов %v, want cfg=0 ext=1", changedBy)
	}

	after := sourceFileIDs(t, st, "cfg", cfgFiles...)
	for _, rel := range cfgFiles {
		if before[rel] != after[rel] {
			t.Errorf("cfg/%s: строка source_file пересоздана, хотя компонент не менялся", rel)
		}
	}
	for rel, rec := range restarted.corpusFor("cfg").files {
		if !rec.hydrated {
			t.Errorf("cfg/%s: файл нетронутого компонента прочитан и разобран", rel)
		}
	}

	// Прогон без единой правки на диске не разбирает ничего.
	idle := restartService(t, st, restarted, m, Config{})
	res, err = idle.Reindex(ctx, ModeIncremental, "")
	if err != nil {
		t.Fatalf("Reindex(incremental) без правок: %v", err)
	}
	for _, c := range res.Components {
		if c.FilesChanged != 0 {
			t.Errorf("прогон без правок: компонент %s переопубликовал %d файлов", c.Component, c.FilesChanged)
		}
		for rel, rec := range idle.corpusFor(c.Component).files {
			if !rec.hydrated {
				t.Errorf("прогон без правок: %s/%s прочитан и разобран", c.Component, rel)
			}
		}
	}
}

// TestRestartTouchOnlyUpdatesFingerprint: у файла сдвинулось только время
// изменения. Факты не переопубликуются, а фингерпринт в индексе обновляется:
// иначе после следующего перезапуска файл снова выглядел бы изменённым, и
// компонент читался бы с диска целиком при каждом первом прогоне.
func TestRestartTouchOnlyUpdatesFingerprint(t *testing.T) {
	cases := []struct {
		name          string
		restartBefore bool // прогон идёт в новом процессе, корпус восстановлен из индекса
	}{
		{"после перезапуска", true},
		{"тот же процесс", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := openTestStore(t)
			root := writeFixtureComponent(t)
			m := testManifest(t, root)

			svc := NewService(st, "proj", m, nil, Config{})
			t.Cleanup(func() { svc.Close() })
			if _, err := svc.Reindex(ctx, ModeFull, ""); err != nil {
				t.Fatalf("Reindex(full): %v", err)
			}
			if tc.restartBefore {
				svc = restartService(t, st, svc, m, Config{})
			}

			touched := filepath.Join(root, filepath.FromSlash(fixtureManager))
			touchFuture(t, touched)
			info, err := os.Stat(touched)
			if err != nil {
				t.Fatal(err)
			}

			res, err := svc.Reindex(ctx, ModeIncremental, "")
			if err != nil {
				t.Fatalf("Reindex(incremental): %v", err)
			}
			if res.Components[0].FilesChanged != 0 {
				t.Errorf("FilesChanged = %d, want 0: содержимое не менялось", res.Components[0].FilesChanged)
			}
			err = st.Read(ctx, func(tx *store.ReadTx) error {
				rows, err := tx.SourceFilesByComponent("cfg")
				if err != nil {
					return err
				}
				for _, r := range rows {
					if r.RelPath == fixtureManager && r.MtimeNS != info.ModTime().UnixNano() {
						t.Errorf("source_file.mtime_ns = %d, want %d (время файла на диске)", r.MtimeNS, info.ModTime().UnixNano())
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Read: %v", err)
			}

			svc = restartService(t, st, svc, m, Config{})
			changed, err := svc.precheckChangedCount(ctx)
			if err != nil {
				t.Fatalf("precheckChangedCount: %v", err)
			}
			if changed != 0 {
				t.Errorf("после перезапуска precheckChangedCount = %d, want 0: фингерпринт в индексе не обновлён", changed)
			}
		})
	}
}

// TestRestartWithoutPreviousBlobRepublishesAll: образ прежней версии
// изменённого файла из индекса не поднялся. Дельту имён посчитать не из чего,
// и компонент переопубликуется целиком с диагностикой, как до ADR-040: пустая
// дельта молча оставила бы в индексе неверное разрешение ссылок.
func TestRestartWithoutPreviousBlobRepublishesAll(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := writeFixtureComponent(t)
	m := testManifest(t, root)

	svc := NewService(st, "proj", m, nil, Config{})
	if _, err := svc.Reindex(ctx, ModeFull, ""); err != nil {
		t.Fatalf("Reindex(full): %v", err)
	}
	restarted := restartService(t, st, svc, m, Config{})

	changed := filepath.Join(root, filepath.FromSlash(fixtureCommonModule))
	mustWrite(t, changed, `
Функция Помощь() Экспорт
	Возврат "v2";
КонецФункции
`)
	touchFuture(t, changed)

	// Восстановленная запись указывает на образ, которого в индексе нет.
	restarted.opMu.Lock()
	restarted.ensureHydrated(ctx, "cfg").files[fixtureCommonModule].contentHash = "нет-такого-образа"
	restarted.opMu.Unlock()

	res, err := restarted.Reindex(ctx, ModeIncremental, "")
	if err != nil {
		t.Fatalf("Reindex(incremental): %v", err)
	}
	if res.Components[0].FilesChanged != 4 {
		t.Errorf("FilesChanged = %d, want 4: без прежней версии компонент переопубликуется целиком", res.Components[0].FilesChanged)
	}
	found := false
	for _, d := range res.Components[0].Diagnostics {
		if d.Code == "index_previous_state_unavailable" && d.File == fixtureCommonModule {
			found = true
		}
	}
	if !found {
		t.Errorf("нет диагностики index_previous_state_unavailable: %+v", res.Components[0].Diagnostics)
	}
	err = st.Read(ctx, func(tx *store.ReadTx) error {
		bad, err := tx.Validate()
		if err != nil {
			return err
		}
		if len(bad) != 0 {
			t.Errorf("Validate() = %v, want пусто", bad)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
}
