package analyzers

import "golang.org/x/tools/go/analysis"

// DefaultAnalyzers returns the core Gusset boundary analyzers (R4, R5, R1).
func DefaultAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		R4Analyzer,
		R5Analyzer,
		R1Analyzer,
	}
}

// AllAnalyzers returns all Gusset analyzers including static R6/R16 and
// Buffer/Submit lifecycle checks.
func AllAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		R4Analyzer,
		R5Analyzer,
		R1Analyzer,
		R6Analyzer,
		BufferTicketAnalyzer,
	}
}

// GateAnalyzers returns the analyzers intended for compile-time build gates such as
// GoSree's gosree-gate (R4, R5, static R6/R16, and Buffer/Submit lifecycle). R1
// wrapper completeness is omitted because build gates check arbitrary consumer
// packages rather than only the FFI wrapper package.
func GateAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		R4Analyzer,
		R5Analyzer,
		R6Analyzer,
		BufferTicketAnalyzer,
	}
}
