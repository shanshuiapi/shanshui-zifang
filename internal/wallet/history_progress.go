package wallet

import "maps"

// The native asset of a custom RPC has no address index. Its locally signed
// payments are still visible, but cannot establish native history coverage.
func (n Network) tracksHistory(a Asset) bool { return a.Contract != "" || n.indexer != "" }

func (n Network) supportsHistory() bool { return n.indexer != "" || len(n.Assets) > 1 }

func (n Network) historyPending(s Snapshot) bool {
	return n.supportsHistory() && !n.genericArchiveComplete(s)
}

// A first live read can have chosen its recent window just before an
// independent archive committed a different initial head. Only attach it if
// the two ranges overlap/touch; otherwise retry against the durable anchor.
func (s Snapshot) acceptsHistoryForward(before, read Snapshot) bool {
	if before.Through != 0 || before.HistoryAnchor != 0 || s.HistoryAnchor == 0 || read.Through == 0 {
		return true
	}
	return read.Through >= s.HistoryAnchor && read.HistoryStart-1 <= s.HistoryAnchor
}

func (n Network) genericArchiveComplete(s Snapshot) bool {
	floor := max(int64(1), s.HistoryFloor)
	if !s.HistoryComplete || !n.supportsHistory() || s.HistoryStart < 1 || s.HistoryStart > floor {
		return false
	}
	for _, a := range n.Assets {
		if !n.tracksHistory(a) {
			continue
		}
		if s.HistoryStarts != nil {
			if start := s.HistoryStarts[a.key()]; start < 1 || start > floor {
				return false
			}
		} else if _, known := s.Quiet[a.key()]; !known {
			return false
		}
	}
	return true
}

func (n Network) archiveComplete(s Snapshot) bool {
	return n.genericArchiveComplete(s) && !n.incomingPending(s)
}

// Reverse boundaries are inclusive. Through+1 represents a newly followed
// asset with an empty reverse range. Old snapshots without a lower bound may
// have truncated the last block itself, so that block must be read again.
func (s *Snapshot) prepareHistory(n Network, first, head int64) {
	if s.HistoryAnchor == 0 {
		s.HistoryAnchor = s.Through
		if s.HistoryAnchor == 0 {
			s.HistoryAnchor = head
		}
	}
	legacy := s.HistoryStarts == nil
	starts := make(map[string]int64, len(n.Assets))
	for _, a := range n.Assets {
		if !n.tracksHistory(a) {
			continue
		}
		k := a.key()
		start := s.HistoryStarts[k]
		if start == 0 && legacy {
			if _, known := s.Quiet[k]; known {
				start = s.HistoryStart
			}
		}
		if start == 0 {
			start = first
		}
		starts[k] = start
	}
	s.HistoryStarts = starts
	s.HistoryPrefixes = maps.Clone(s.HistoryPrefixes)
	s.summarizeHistory()
}

func (s *Snapshot) summarizeHistory() {
	var start int64
	for _, x := range s.HistoryStarts {
		start = max(start, x)
	}
	s.HistoryStart = start
	s.HistoryComplete = start > 0 && start <= max(int64(1), s.HistoryFloor)
}

func (n Network) resetArchive(s *Snapshot) {
	s.HistoryGeneration++
	s.ArchiveCheckedAt = 0
	s.KeepHistory = true
	anchor := s.Through
	if anchor == 0 {
		anchor = s.HistoryAnchor
	}
	s.HistoryAnchor = anchor
	s.HistoryNativePage = ""
	s.TronReverse = nil
	s.HistorySpan = 0
	s.ArchiveFirst = nil
	s.HistoryPrefixes = nil
	s.HistoryStarts = nil
	s.HistoryStart, s.HistoryComplete = 0, false
	if anchor > 0 {
		s.HistoryStarts = make(map[string]int64)
		s.prepareHistory(n, anchor+1, anchor)
	}
	s.resetIncoming()
}

func (s *Snapshot) copyArchiveProgress(from Snapshot) {
	s.HistoryAnchor = from.HistoryAnchor
	s.HistoryStarts = from.HistoryStarts
	s.HistoryPrefixes = from.HistoryPrefixes
	s.HistoryStart = from.HistoryStart
	s.HistoryFloor = from.HistoryFloor
	s.HistoryNativePage = from.HistoryNativePage
	s.TronReverse = from.TronReverse
	s.HistorySpan = from.HistorySpan
	s.HistoryComplete = from.HistoryComplete
	s.KeepHistory = s.KeepHistory || from.KeepHistory
}

func (s Snapshot) archiveProgressEqual(other Snapshot) bool {
	return s.HistoryGeneration == other.HistoryGeneration && s.HistoryAnchor == other.HistoryAnchor && s.TronReverse == other.TronReverse &&
		s.HistoryStart == other.HistoryStart && s.HistoryFloor == other.HistoryFloor &&
		s.HistoryComplete == other.HistoryComplete && s.HistoryNativePage == other.HistoryNativePage && s.HistorySpan == other.HistorySpan &&
		maps.Equal(s.HistoryStarts, other.HistoryStarts) && maps.Equal(s.HistoryPrefixes, other.HistoryPrefixes)
}

// A live read may finish while an archive page (or a manual reset) commits.
// Keep those boundaries and add only the coverage newly introduced by live
// initialization. Existing keys can only move backwards in the archive.
func (s *Snapshot) installHistoryForward(before, read Snapshot) {
	s.Through, s.Quiet, s.MonitorBlock = read.Through, read.Quiet, read.MonitorBlock
	s.TronForward = read.TronForward
	s.KeepHistory = s.KeepHistory || read.KeepHistory
	if s.archiveProgressEqual(before) {
		s.copyArchiveProgress(read)
		return
	}
	if s.HistoryAnchor == 0 {
		s.HistoryAnchor = read.HistoryAnchor
	}
	starts := maps.Clone(s.HistoryStarts)
	if starts == nil {
		starts = make(map[string]int64)
	}
	for k, start := range read.HistoryStarts {
		if _, exists := starts[k]; !exists {
			starts[k] = start
		}
	}
	s.HistoryStarts = starts
	s.summarizeHistory()
}
