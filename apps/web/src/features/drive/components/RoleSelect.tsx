import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { roleLabel } from '../shareLib'

/** A role picker over the roles the caller may give. */
export function RoleSelect({ value, roles, onChange, label, disabled, className }: { value: string; roles: readonly string[]; onChange: (role: string) => void; label: string; disabled?: boolean; className?: string }) {
  // A role the caller cannot give (a manager's) still shows as the current value.
  const options = roles.includes(value) ? roles : [value, ...roles]
  return (
    <Select items={options.map((role) => ({ value: role, label: roleLabel(role) }))} value={value} disabled={disabled} onValueChange={(next) => next && onChange(next)}>
      <SelectTrigger size="sm" aria-label={label} className={className ?? 'w-32'}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {options.map((role) => (
          <SelectItem key={role} value={role} disabled={!roles.includes(role)}>
            {roleLabel(role)}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}
