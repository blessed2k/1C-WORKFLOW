package index

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/blessed2k/1C-WORKFLOW/internal/store"
	"github.com/blessed2k/1C-WORKFLOW/internal/workspace"
)

// parseTask — один файл, ожидающий разбора: relPath для identity, absRoot —
// корень компонента, от которого воркер сам считает безопасный путь чтения.
type parseTask struct {
	relPath string
	absRoot string
	// knownHash: хэш содержимого, с которым файл уже лежит в индексе (пусто у
	// нового файла). Совпал с прочитанным: образ в blob уже есть, сжимать и
	// отдавать его писателю незачем. После перезапуска так читается весь
	// компонент (ADR-040), и без этого каждый его файл сжимался бы заново.
	knownHash string
}

// parseResult: исход разбора одного файла (запись + образ для blob, уже
// захэшированный и сжатый) или ошибка чтения с диска. Сырых байтов здесь
// нет: XML-файл после разбора больше никому не нужен, и держать его до
// публикации значило бы держать в памяти весь корпус (issue #3, шаг 1).
// Образ пуст (blob.Hash() == ""), когда содержимое совпало с knownHash.
type parseResult struct {
	rec  *fileRecord
	blob store.PreparedBlob
	err  error
}

// runParsePool разбирает tasks параллельно через bounded worker pool (§17
// п.3: по числу ядер, лимит через workers). Отмена по ctx: воркеры проверяют
// ctx.Err() перед каждым файлом и не начинают новых чтений после отмены —
// уже стартовавшие дочитываются, но новых не открывается. Возвращает то, что
// успело разобраться, и саму ошибку отмены (вызывающий решает, что делать:
// частичный результат отменённого прохода в публикацию не идёт).
//
// blobSink, если задан, получает образ каждого разобранного файла прямо по
// мере готовности, в горутине вызывающего (писатель в это время свободен), и
// в результат образ уже не попадает: сжатые байты не копятся до конца
// разбора всего корпуса (issue #3, шаг 1). Ошибка приёмника становится
// ошибкой прохода, следующие образы ему уже не отдаются.
func runParsePool(ctx context.Context, workers int, tasks []parseTask, blobSink func(store.PreparedBlob) error) ([]parseResult, error) {
	if workers <= 0 {
		workers = 1
	}
	if len(tasks) == 0 {
		return nil, nil
	}

	in := make(chan parseTask)
	out := make(chan parseResult, len(tasks))

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range in {
				if ctx.Err() != nil {
					out <- parseResult{err: ctx.Err()}
					continue
				}
				// SafeJoin: единственная точка валидации путей. Зовётся здесь,
				// перед чтением, а не при обходе корня: на Windows раскрытие
				// симлинков стоит около 0,8 мс на файл (76 с из 82 с обхода
				// выгрузки в 95 тысяч файлов), а файлу, который прогон не
				// открывает, безопасный путь не нужен (ADR-040). Путь, не
				// прошедший проверку, не читается и в результат не попадает,
				// как если бы обход его не нашёл.
				absPath, err := workspace.SafeJoin(t.absRoot, t.relPath)
				if err != nil {
					continue
				}
				data, err := os.ReadFile(absPath)
				if err != nil {
					out <- parseResult{err: fmt.Errorf("чтение %s: %w", t.relPath, err)}
					continue
				}
				if t.knownHash != "" {
					if hash := store.HashContent(data); hash == t.knownHash {
						out <- parseResult{rec: parseHashedFile(t.relPath, data, hash)}
						continue
					}
				}
				rec, blob, err := prepareFile(t.relPath, data)
				if err != nil {
					out <- parseResult{err: fmt.Errorf("образ %s: %w", t.relPath, err)}
					continue
				}
				out <- parseResult{rec: rec, blob: blob}
			}
		}()
	}

	go func() {
		defer close(in)
		for _, t := range tasks {
			select {
			case in <- t:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(out)
	}()

	results := make([]parseResult, 0, len(tasks))
	var firstErr error
	for r := range out {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		if blobSink != nil {
			if firstErr == nil && r.blob.Hash() != "" {
				if err := blobSink(r.blob); err != nil {
					firstErr = fmt.Errorf("образ %s: %w", r.rec.relPath, err)
				}
			}
			r.blob = store.PreparedBlob{}
		}
		results = append(results, r)
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return results, firstErr
}
