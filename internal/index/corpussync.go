package index

import (
	"context"
	"errors"
	"fmt"

	"github.com/blessed2k/1C-WORKFLOW/internal/domain"
	"github.com/blessed2k/1C-WORKFLOW/internal/store"
)

// Сверка корпуса с индексом (ADR-041). Индекс одного проекта открывают
// несколько процессов сразу: сервер каждой сессии и отдельный процесс, которым
// индекс догоняют по расписанию. Резидентный корпус у каждого свой, и запись
// другого процесса его не меняет: сервис продолжал сравнивать диск с
// фингерпринтами прошлого поколения, отвечал stale на свежем индексе до конца
// жизни процесса, а его собственный прогон публиковал уже опубликованное.
//
// Корпус поэтому действителен ровно для одного поколения индекса
// (Service.corpusGen). Перед каждым обходом диска и перед каждым инкрементом
// поколение сверяется; разошлось — корпус сбрасывается и восстанавливается из
// source_file заново, как после перезапуска процесса.

// errCorpusOutdated: поколение индекса на входе в write-транзакцию не то, с
// которым сверен корпус. Транзакция откатывается, не опубликовав ничего.
var errCorpusOutdated = errors.New("index: индекс изменён другим процессом, корпус устарел")

// foreignWriteAttempts: сколько раз инкремент начинает заново, если между
// сверкой корпуса и его write-транзакцией успевает записать другой процесс.
// Окно между ними: одно чтение source_file, и вторая попытка почти всегда
// последняя; предел нужен только от писателя, который не останавливается.
const foreignWriteAttempts = 3

// syncCorpusLocked сверяет корпус с текущим поколением индекса и сбрасывает
// его, если с прошлой сверки в индекс записал другой процесс.
//
// Вызывать с захваченным opMu и ВНЕ открытой write-транзакции store: сверка
// открывает собственную read-транзакцию. Гидратация сброшенного корпуса идёт
// позже отдельными чтениями, и запись другого процесса между ними даёт корпус
// новее запомненного поколения: следующая сверка сбросит его ещё раз, а
// публикацию по такому корпусу не пропустит проверка в write-транзакции
// (reindexLocked).
func (s *Service) syncCorpusLocked(ctx context.Context) error {
	var gen int64
	err := s.st.Read(ctx, func(tx *store.ReadTx) error {
		var readErr error
		gen, readErr = tx.GenerationNumber()
		return readErr
	})
	if err != nil {
		return fmt.Errorf("поколение индекса не прочитано: %w", err)
	}
	if s.corpusGenKnown && gen == s.corpusGen {
		return nil
	}
	if s.corpusGenKnown {
		s.forgetCorpusLocked()
	}
	s.corpusGen, s.corpusGenKnown = gen, true
	return nil
}

// forgetCorpusLocked выбрасывает всё, что сервис помнит об индексе сам:
// корпус компонентов и список диагностик своего последнего прогона. Источником
// обоих снова становится store: корпус восстановит ensureHydrated, диагностики
// Status прочтёт из эпохи (reindexedHere снят).
func (s *Service) forgetCorpusLocked() {
	s.corpora = make(map[domain.ComponentID]*componentCorpus)
	s.stateMu.Lock()
	s.lastDiagnostics = nil
	s.reindexedHere = false
	s.stateMu.Unlock()
}
