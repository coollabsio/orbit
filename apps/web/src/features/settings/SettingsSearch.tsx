import { sidebarSearchClass } from '@/components/common/sidebarSearch'
import { Search4 } from 'reicon-react'

export function SettingsSearch({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  return (
    <label className={sidebarSearchClass}>
      <Search4 className="size-4 shrink-0 opacity-90" />
      <input
        type="search"
        aria-label="Search settings"
        placeholder="Search settings"
        value={value}
        onChange={(event) => onChange(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === 'Escape') onChange('')
        }}
        className="min-w-0 flex-1 bg-transparent font-medium text-foreground outline-none placeholder:text-muted-foreground"
      />
    </label>
  )
}
