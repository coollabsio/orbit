import type { Sample, SignalLevel } from '@orbit/calls/quality'
import { cn } from 'cn'
import { Tip } from '@/components/common/Tip'

const LABEL: Record<SignalLevel, string> = { good: 'Good', weak: 'Weak', bad: 'Bad' }

/** Three bars for the connection, with the numbers in a tooltip. */
export function SignalBars({ level, sample, route = 'P2P', className }: { level: SignalLevel; sample?: Sample; route?: string; className?: string }) {
  const lit = level === 'good' ? 3 : level === 'weak' ? 2 : 1
  const color = level === 'good' ? 'bg-emerald-500' : level === 'weak' ? 'bg-amber-400' : 'bg-red-500'
  const detail = sample
    ? `${LABEL[level]} · ${sample.rttMs} ms · ${(sample.loss * 100).toFixed(1)}% loss${sample.availableKbps ? ` · ${(sample.availableKbps / 1000).toFixed(1)} Mb/s` : ''} · ${route}`
    : `${LABEL[level]} · ${route}`
  return (
    <Tip label={detail}>
      <span className={cn('inline-flex h-3 items-end gap-[2px]', className)} aria-label={`Connection ${LABEL[level]}`} role="img">
        {[5, 8, 12].map((height, index) => (
          <span key={height} className={cn('w-[3px] rounded-[1px]', index < lit ? color : 'bg-current opacity-20')} style={{ height }} />
        ))}
      </span>
    </Tip>
  )
}
