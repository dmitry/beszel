import { t } from "@lingui/core/macro"
import { Fragment, type ReactNode, useRef, useMemo } from "react"
import AreaChartDefault, { type DataPoint } from "@/components/charts/area-chart"
import LineChartDefault from "@/components/charts/line-chart"
import { Unit } from "@/lib/enums"
import { decimalString, formatBytes, toFixedFloat } from "@/lib/utils"
import type { ChartData, GPUData, SystemStatsRecord } from "@/types"
import { ChartCard } from "../chart-card"

/** Most processes shown in a VRAM chart; the rest count as other */
const maxVramProcesses = 10

/** GPU power draw chart for the main grid */
export function GpuPowerChart({
	chartData,
	grid,
	dataEmpty,
}: {
	chartData: ChartData
	grid: boolean
	dataEmpty: boolean
}) {
	const packageKey = " package"
	const statsRef = useRef(chartData.systemStats)
	statsRef.current = chartData.systemStats

	// Derive GPU power config key (cheap per render)
	let gpuPowerKey = ""
	for (let i = chartData.systemStats.length - 1; i >= 0; i--) {
		const gpus = chartData.systemStats[i].stats?.g
		if (gpus) {
			const parts: string[] = []
			for (const id in gpus) {
				const gpu = gpus[id] as GPUData
				if (gpu.p !== undefined) parts.push(`${id}:${gpu.n}`)
				if (gpu.pp !== undefined) parts.push(`${id}:${gpu.n}${packageKey}`)
			}
			gpuPowerKey = parts.sort().join("\0")
			break
		}
	}

	const dataPoints = useMemo((): DataPoint[] => {
		if (!gpuPowerKey) return []
		const totals = new Map<string, { label: string; gpuId: string; isPackage: boolean; total: number }>()
		for (const record of statsRef.current) {
			const gpus = record.stats?.g
			if (!gpus) continue
			for (const id in gpus) {
				const gpu = gpus[id] as GPUData
				const key = gpu.n
				const existing = totals.get(key)
				if (existing) {
					existing.total += gpu.p ?? 0
				} else {
					totals.set(key, { label: gpu.n, gpuId: id, isPackage: false, total: gpu.p ?? 0 })
				}
				if (gpu.pp !== undefined) {
					const pkgKey = `${gpu.n}${packageKey}`
					const existingPkg = totals.get(pkgKey)
					if (existingPkg) {
						existingPkg.total += gpu.pp
					} else {
						totals.set(pkgKey, { label: pkgKey, gpuId: id, isPackage: true, total: gpu.pp })
					}
				}
			}
		}
		const sorted = Array.from(totals.values()).sort((a, b) => b.total - a.total)
		return sorted.map(
			(entry, i): DataPoint => ({
				label: entry.label,
				dataKey: (data: SystemStatsRecord) => {
					const gpu = data.stats?.g?.[entry.gpuId]
					return entry.isPackage ? (gpu?.pp ?? 0) : (gpu?.p ?? 0)
				},
				color: `hsl(${226 + (((i * 360) / sorted.length) % 360)}, 65%, 52%)`,
				opacity: 1,
			})
		)
	}, [gpuPowerKey])

	return (
		<ChartCard
			empty={dataEmpty}
			grid={grid}
			title={t`GPU Power Draw`}
			description={t`Average power consumption of GPUs`}
		>
			<LineChartDefault
				legend={dataPoints.length > 1}
				chartData={chartData}
				dataPoints={dataPoints}
				itemSorter={(a: { value: number }, b: { value: number }) => b.value - a.value}
				tickFormatter={(val) => `${toFixedFloat(val, 2)}W`}
				contentFormatter={({ value }) => `${decimalString(value)}W`}
			/>
		</ChartCard>
	)
}

/** GPU charts: summary grid (optional power-draw slot + engines) above a per-GPU usage/VRAM grid. Separate
 *  grids keep each GPU's usage and VRAM cards paired, while odd:last-of-type stretches a lone summary card */
export function GpuCharts({
	chartData,
	grid,
	dataEmpty,
	lastGpus,
	hasGpuEnginesData,
	children,
}: {
	chartData: ChartData
	grid: boolean
	dataEmpty: boolean
	lastGpus: Record<string, GPUData>
	hasGpuEnginesData: boolean
	children?: ReactNode
}) {
	const gpuIds = Object.keys(lastGpus)
	return (
		<div className="grid gap-4">
			{(children || hasGpuEnginesData) && (
				<div className="grid xl:grid-cols-2 gap-4">
					{children}
					{hasGpuEnginesData && (
						<ChartCard
							legend={true}
							empty={dataEmpty}
							grid={grid}
							title={t`GPU Engines`}
							description={t`Average utilization of GPU engines`}
						>
							<GpuEnginesChart chartData={chartData} />
						</ChartCard>
					)}
				</div>
			)}
			{gpuIds.length > 0 && (
				<div className="grid xl:grid-cols-2 gap-4">
					{gpuIds.map((id) => {
						const gpu = lastGpus[id] as GPUData
						return (
							<Fragment key={id}>
								<ChartCard
									empty={dataEmpty}
									grid={grid}
									title={`${gpu.n} ${t`Usage`}`}
									description={t`Average utilization of ${gpu.n}`}
								>
									<AreaChartDefault
										chartData={chartData}
										dataPoints={[
											{
												label: t`Usage`,
												dataKey: ({ stats }) => stats?.g?.[id]?.u ?? 0,
												color: 1,
												opacity: 0.35,
											},
										]}
										tickFormatter={(val) => `${toFixedFloat(val, 2)}%`}
										contentFormatter={({ value }) => `${decimalString(value)}%`}
									/>
								</ChartCard>

								{((gpu.mt ?? 0) > 0 || gpu.pm) && (
									<ChartCard
										legend={!!gpu.pm}
										empty={dataEmpty}
										grid={grid}
										title={`${gpu.n} VRAM`}
										description={t`Precise utilization at the recorded time`}
									>
										<GpuVramChart chartData={chartData} gpuId={id} max={gpu.mt || undefined} />
									</ChartCard>
								)}
							</Fragment>
						)
					})}
				</div>
			)}
		</div>
	)
}

function vramTickFormatter(val: number) {
	const { value, unit } = formatBytes(val, false, Unit.Bytes, true)
	return `${toFixedFloat(value, value >= 10 ? 0 : 1)} ${unit}`
}

function vramContentFormatter({ value }: { value: number }) {
	const { value: convertedValue, unit } = formatBytes(value, false, Unit.Bytes, true)
	return `${decimalString(convertedValue)} ${unit}`
}

/** GPU VRAM chart, stacked by process when the agent reports VRAM per process */
function GpuVramChart({ chartData, gpuId, max }: { chartData: ChartData; gpuId: string; max?: number }) {
	// Processes with the most VRAM over the chart period, as a stable config key
	const processKey = useMemo(() => {
		const totals = new Map<string, number>()
		for (const record of chartData.systemStats) {
			const processes = record.stats?.g?.[gpuId]?.pm
			if (!processes) continue
			for (const name in processes) {
				totals.set(name, (totals.get(name) ?? 0) + processes[name])
			}
		}
		return Array.from(totals.entries())
			.sort((a, b) => b[1] - a[1])
			.slice(0, maxVramProcesses)
			.map(([name]) => name)
			.join("\0")
	}, [chartData.systemStats, gpuId])

	const dataPoints = useMemo((): DataPoint[] => {
		if (!processKey) {
			return [
				{
					label: t`Usage`,
					dataKey: ({ stats }: SystemStatsRecord) => stats?.g?.[gpuId]?.mu ?? 0,
					color: 2,
					opacity: 0.25,
				},
			]
		}
		const names = processKey.split("\0")
		const points: DataPoint[] = names.map((name, i) => ({
			label: name,
			dataKey: ({ stats }: SystemStatsRecord) => stats?.g?.[gpuId]?.pm?.[name] ?? 0,
			color: `hsl(${(200 + (i * 360) / names.length) % 360}, 65%, 52%)`,
			opacity: 0.35,
			stackId: "a",
		}))
		// VRAM of smaller processes and of the driver
		points.push({
			label: t`Other`,
			dataKey: ({ stats }: SystemStatsRecord) => {
				const gpu = stats?.g?.[gpuId]
				if (!gpu) return null
				let listed = 0
				for (const name of names) {
					listed += gpu.pm?.[name] ?? 0
				}
				return Math.max(0, (gpu.mu ?? 0) - listed)
			},
			color: "hsl(220, 10%, 55%)",
			opacity: 0.25,
			stackId: "a",
		})
		return points
	}, [processKey, gpuId])

	return (
		<AreaChartDefault
			chartData={chartData}
			dataPoints={dataPoints}
			max={max}
			legend={!!processKey}
			showTotal={!!processKey}
			itemSorter={(a: { value: number }, b: { value: number }) => b.value - a.value}
			tickFormatter={vramTickFormatter}
			contentFormatter={vramContentFormatter}
		/>
	)
}

function GpuEnginesChart({ chartData }: { chartData: ChartData }) {
	// Derive stable engine config key (cheap per render)
	let enginesKey = ""
	for (let i = chartData.systemStats.length - 1; i >= 0; i--) {
		const gpus = chartData.systemStats[i].stats?.g
		if (!gpus) continue
		for (const id in gpus) {
			if (gpus[id].e) {
				enginesKey = id + "\0" + Object.keys(gpus[id].e).sort().join("\0")
				break
			}
		}
		if (enginesKey) break
	}

	const { gpuId, dataPoints } = useMemo((): { gpuId: string | null; dataPoints: DataPoint[] } => {
		if (!enginesKey) return { gpuId: null, dataPoints: [] }
		const parts = enginesKey.split("\0")
		const gId = parts[0]
		const engineNames = parts.slice(1)
		return {
			gpuId: gId,
			dataPoints: engineNames.map((engine, i) => ({
				label: engine,
				dataKey: ({ stats }: SystemStatsRecord) => stats?.g?.[gId]?.e?.[engine] ?? 0,
				color: `hsl(${140 + (((i * 360) / engineNames.length) % 360)}, 65%, 52%)`,
				opacity: 0.35,
			})),
		}
	}, [enginesKey])

	if (!gpuId) {
		return null
	}

	return (
		<LineChartDefault
			legend={true}
			chartData={chartData}
			dataPoints={dataPoints}
			tickFormatter={(val) => `${toFixedFloat(val, 2)}%`}
			contentFormatter={({ value }) => `${decimalString(value)}%`}
		/>
	)
}
