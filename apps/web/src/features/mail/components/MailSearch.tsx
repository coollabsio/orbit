import { useId, useState, type Ref } from 'react'
import { SearchNormal, Xmark } from 'reicon-react'
import { InputGroup, InputGroupAddon, InputGroupButton, InputGroupInput } from '@/components/ui/input-group'
import { searchSuggestions } from '@/features/mail/mailLib'

/**
 * The mail search box: words and the operators of spec §8.3 (`from:`, `to:`, `subject:`, `label:`, `in:`,
 * `is:unread`, `is:starred`, `has:attachment`, `before:`, `after:`), with completions for the word being typed.
 * An empty box lists the operators with what each finds. Enter searches; ↑/↓ pick a completion, Enter or Tab takes
 * it, Escape closes the list. The clear button leaves the search.
 */
export function MailSearch({
  defaultQuery,
  labels,
  people,
  inputRef,
  onSearch,
}: {
  defaultQuery: string
  /** Label names, for `label:`. */
  labels: readonly string[]
  /** Known addresses, for `from:` and `to:`. */
  people: readonly string[]
  inputRef?: Ref<HTMLInputElement>
  onSearch: (query: string) => void
}) {
  const listId = useId()
  const [value, setValue] = useState(defaultQuery)
  const [open, setOpen] = useState(false)
  const [active, setActive] = useState(-1)
  const suggestions = open ? searchSuggestions(value, { labels, people }) : []
  const shown = suggestions.length > 0
  const help = shown && suggestions[0].hint !== undefined

  const take = (query: string) => {
    setValue(query)
    setActive(-1)
  }

  return (
    <div className="relative min-w-0 flex-1">
      <InputGroup className="h-7">
        <InputGroupAddon>
          <SearchNormal className="size-3.5" />
        </InputGroupAddon>
        <InputGroupInput
          ref={inputRef}
          type="search"
          role="combobox"
          aria-label="Search mail"
          aria-autocomplete="list"
          aria-expanded={shown}
          aria-controls={shown ? listId : undefined}
          aria-activedescendant={shown && active >= 0 ? `${listId}-${active}` : undefined}
          placeholder="Search mail"
          className="text-[0.8125rem] md:text-[0.8125rem]"
          value={value}
          onChange={(event) => {
            setValue(event.target.value)
            setOpen(true)
            setActive(-1)
          }}
          onFocus={() => setOpen(true)}
          onBlur={() => setOpen(false)}
          onKeyDown={(event) => {
            if (event.key === 'ArrowDown' && shown) {
              event.preventDefault()
              setActive((index) => (index + 1) % suggestions.length)
            } else if (event.key === 'ArrowUp' && shown) {
              event.preventDefault()
              setActive((index) => (index <= 0 ? suggestions.length - 1 : index - 1))
            } else if (event.key === 'Tab' && shown && !event.shiftKey) {
              event.preventDefault()
              take(suggestions[Math.max(active, 0)].query)
            } else if (event.key === 'Enter') {
              event.preventDefault()
              if (shown && active >= 0) take(suggestions[active].query)
              else {
                setOpen(false)
                onSearch(value.trim())
              }
            } else if (event.key === 'Escape') {
              if (shown) {
                event.preventDefault()
                setOpen(false)
              } else event.currentTarget.blur()
            }
          }}
        />
        {value ? (
          <InputGroupAddon align="inline-end">
            <InputGroupButton
              size="icon-xs"
              className="text-muted-foreground"
              aria-label="Clear the search"
              // the input keeps the focus
              onMouseDown={(event) => event.preventDefault()}
              onClick={() => {
                setValue('')
                setActive(-1)
                onSearch('')
              }}
            >
              <Xmark className="size-3" />
            </InputGroupButton>
          </InputGroupAddon>
        ) : null}
      </InputGroup>
      {shown ? (
        <div
          id={listId}
          role="listbox"
          aria-label={help ? 'Search operators' : 'Search suggestions'}
          className="absolute inset-x-0 top-full z-50 mt-1 flex flex-col rounded-lg bg-popover p-1 text-popover-foreground shadow-md ring-1 ring-foreground/10"
        >
          {suggestions.map((suggestion, index) => (
            <div
              key={suggestion.label}
              id={`${listId}-${index}`}
              role="option"
              aria-selected={index === active}
              data-active={index === active || undefined}
              className="flex min-w-0 cursor-default items-baseline gap-3 rounded-md px-2 py-1 text-xs data-active:bg-accent data-active:text-accent-foreground hover:bg-accent hover:text-accent-foreground"
              // the input keeps the focus
              onMouseDown={(event) => event.preventDefault()}
              onClick={() => take(suggestion.query)}
            >
              {/* with a hint, the names share one column, so each hint sits by its name */}
              <span className={suggestion.hint ? 'w-28 shrink-0 font-mono' : 'min-w-0 truncate font-mono'}>{suggestion.label}</span>
              {suggestion.hint ? <span className="min-w-0 truncate text-muted-foreground">{suggestion.hint}</span> : null}
            </div>
          ))}
        </div>
      ) : null}
    </div>
  )
}
