package index

import (
	"fmt"

	"github.com/blessed2k/1C-WORKFLOW/internal/domain"
	"github.com/blessed2k/1C-WORKFLOW/internal/resolve"
	"github.com/blessed2k/1C-WORKFLOW/internal/store"
	"github.com/blessed2k/1C-WORKFLOW/internal/syntax"
)

// Восстановление состояния «до» на первом прогоне после перезапуска (ADR-040).
//
// Точечному инкременту нужно то, что резидентный корпус копит между прогонами
// одного процесса: разобранные факты ПРЕЖНИХ версий изменённых файлов (из них
// считается дельта имён, affected.go) и разрешение ссылок прошлого поколения
// (corpus.resolved и обратный индекс keyIndex: по ним ищутся файлы, которых
// дельта касается, и видно, у кого исход разрешения сменился). Гидратация
// (ADR-028) этого не даёт, и раньше первый прогон после перезапуска
// переопубликовывал компонент целиком.
//
// Оба недостающих куска выводятся из того, что уже есть: прежняя версия файла
// лежит в blob под хэшем из source_file, а прежнее разрешение ссылок есть
// чистая функция прежнего окружения. Файлы, которых правка не коснулась, к
// этому моменту уже разобраны с диска, и прежний корпус отличается от нового
// только тронутыми файлами.

// restorePreviousState доводит корпус, восстановленный из индекса, до того
// состояния, в котором его оставил бы прошлый прогон того же процесса:
// oldSnapshots получают разобранные факты прежних версий, а corpus.resolved,
// keyIndex и totalRefs заполняются разрешением ссылок против ПРЕЖНЕГО
// окружения. После этого первый прогон идёт тем же путём, что и любой
// следующий (incrementalRepublishSet), и от него не отличается.
//
// corpus.files на входе уже отражает новое состояние: тронутые файлы заменены,
// удалённые убраны, нетронутые разобраны. Возвращает число символов прежнего
// состояния (предохранитель §17 п.7).
//
// Диагностика вместо ошибки: образ прежней версии файла не поднялся из blob.
// Прогон это не останавливает, вызывающий переопубликует компонент целиком.
// corpus.resolved в этом случае не тронут.
func restorePreviousState(tx *store.WriteTx, project domain.ProjectID, comp domain.ComponentID, layer domain.Layer, corpus *componentCorpus, builtins *syntax.Index, changedSet map[string]bool, oldSnapshots map[string]*fileRecord) (int, *domain.Diagnostic, error) {
	for rel, old := range oldSnapshots {
		if old == nil || !old.hydrated {
			continue
		}
		data, err := tx.Blob(old.contentHash)
		if err != nil {
			return 0, &domain.Diagnostic{
				Code:      "index_previous_state_unavailable",
				Severity:  domain.SeverityWarning,
				Component: comp,
				File:      rel,
				Message: fmt.Sprintf(
					"прежняя версия файла не поднята из индекса (%v): компонент %s переопубликован целиком", err, comp),
			}, nil
		}
		rec := parseHashedFile(rel, data, old.contentHash)
		rec.size, rec.mtimeNS, rec.parserVersion = old.size, old.mtimeNS, old.parserVersion
		oldSnapshots[rel] = rec
	}

	// Прежний корпус: новый, в котором тронутые файлы возвращены к прежним
	// версиям, удалённые возвращены, а появившиеся убраны.
	prev := newComponentCorpus(comp)
	for rel, rec := range corpus.files {
		if changedSet[rel] {
			continue
		}
		prev.files[rel] = rec
	}
	for rel, old := range oldSnapshots {
		prev.files[rel] = old
	}

	envInput, err := buildEnvInput(project, comp, layer, prev)
	if err != nil {
		return 0, nil, fmt.Errorf("прежнее окружение %s: %w", comp, err)
	}
	env, err := resolve.NewEnv(envInput, builtins)
	if err != nil {
		return 0, nil, fmt.Errorf("прежнее окружение %s: %w", comp, err)
	}
	resolveAndUpdate(env, prev, nil)

	corpus.resolved, corpus.keyIndex, corpus.totalRefs = prev.resolved, prev.keyIndex, prev.totalRefs
	symbols, _ := totalSymbolCount(prev)
	return symbols, nil, nil
}
