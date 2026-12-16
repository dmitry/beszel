import { t } from "@lingui/core/macro"
import { useStore } from "@nanostores/react"
import { ChevronLeftIcon, ChevronRightIcon, ChevronsRightIcon } from "lucide-react"
import { memo } from "react"
import { IconButton } from "@/components/ui/icon-button"
import { $chartEnd, $chartTime, $retention } from "@/lib/stores"
import { chartTimeData, cn } from "@/lib/utils"

const rangeFormatter = new Intl.DateTimeFormat(undefined, {
	month: "short",
	day: "numeric",
	hour: "numeric",
	minute: "2-digit",
})

/** Days of history to allow browsing when the hub doesn't report its retention */
const defaultHistoryDays = 30

/** Buttons to step the system charts back and forward by their range, and back to the latest data. */
export default memo(function ChartPeriodNav({ className }: { className?: string }) {
	const chartTime = useStore($chartTime)
	const chartEnd = useStore($chartEnd)
	const retention = useStore($retention)

	if (chartTime === "1m") {
		return null
	}

	const { getOffset } = chartTimeData[chartTime]
	const end = chartEnd ?? Date.now()
	const start = getOffset(new Date(end)).getTime()
	const step = end - start
	const keptSeconds = Math.max(...Object.values(retention), defaultHistoryDays * 24 * 3600)
	const oldest = Date.now() - keptSeconds * 1000
	const canGoBack = start - step >= oldest - step / 2

	const goBack = () => $chartEnd.set(end - step)
	const goForward = () => {
		const next = end + step
		// close to now means the latest data, which also keeps updating
		$chartEnd.set(next >= Date.now() - step / 10 ? undefined : next)
	}

	return (
		<div className={cn("flex items-center gap-1", className)}>
			<IconButton variant="outline" size="icon" label={t`Earlier`} disabled={!canGoBack} onClick={goBack}>
				<ChevronLeftIcon className="size-4" />
			</IconButton>
			{chartEnd !== undefined && (
				<>
					<span className="text-xs text-muted-foreground whitespace-nowrap tabular-nums px-1">
						{rangeFormatter.formatRange(new Date(start), new Date(end))}
					</span>
					<IconButton variant="outline" size="icon" label={t`Later`} onClick={goForward}>
						<ChevronRightIcon className="size-4" />
					</IconButton>
					<IconButton variant="outline" size="icon" label={t`Latest`} onClick={() => $chartEnd.set(undefined)}>
						<ChevronsRightIcon className="size-4" />
					</IconButton>
				</>
			)}
		</div>
	)
})
