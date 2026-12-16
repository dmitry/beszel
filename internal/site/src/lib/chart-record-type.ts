import type { ChartTimeData } from "@/types"

type RecordType = ChartTimeData[string]["type"]

/** Interval of each stats record type in ms, from finest to coarsest */
const recordTypeIntervals: Record<RecordType, number> = {
	"1m": 60_000,
	"10m": 60_000 * 10,
	"20m": 60_000 * 20,
	"120m": 60_000 * 120,
	"480m": 60_000 * 480,
	"24h": 60_000 * 1440,
}

/** Most points a chart loads when the hub keeps finer records than the range normally uses */
const maxChartPoints = 1500

/**
 * Returns the record type to chart a range with: the finest type the hub still
 * holds for the start of the range, as long as it stays under maxChartPoints.
 * With the hub's default retention this is the range's own type (`range`).
 */
export function getChartRecordType(
	range: { type: RecordType; expectedInterval: number; maxPoints?: number },
	start: Date,
	end: Date,
	retention: Record<string, number>
) {
	const fallback = { type: range.type, expectedInterval: range.expectedInterval, maxPoints: range.maxPoints ?? 100 }
	// older hubs don't report retention
	if (!Object.keys(retention).length) {
		return fallback
	}
	const reach = Date.now() - start.getTime()
	const span = end.getTime() - start.getTime()
	for (const [type, interval] of Object.entries(recordTypeIntervals) as [RecordType, number][]) {
		const keptMs = (retention[type] ?? 0) * 1000
		// allow one interval of slack, since the range start moves with the clock
		if (keptMs + interval >= reach && span / interval <= maxChartPoints) {
			return { type, expectedInterval: interval, maxPoints: Math.ceil(span / interval) + 10 }
		}
	}
	return fallback
}
