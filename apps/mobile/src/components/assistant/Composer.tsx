import { useState } from 'react'
import { Pressable, View } from 'react-native'

import { useTheme } from '../../theme'
import { Icon } from '../../ui'
import { TextInput } from '../../ui/scaled'

/**
 * The message box. While a run works, Stop ends it; while the run waits on an approval or an answer, the box says so
 * and stays closed. It never fades: it is where the person returns.
 */
export function Composer({ onSend, onStop, busy, waitingFor, autoFocus = false }: { onSend: (text: string) => void; onStop?: () => void; busy: boolean; waitingFor?: 'approval' | 'input' | null; autoFocus?: boolean }) {
  const { colors, scheme } = useTheme()
  const [text, setText] = useState('')
  const blocked = busy || !!waitingFor
  const canSend = !!text.trim() && !blocked
  const send = () => {
    const message = text.trim()
    if (!message || blocked) return
    onSend(message)
    setText('')
  }
  const placeholder = waitingFor === 'approval' ? 'Approve or deny above to go on' : waitingFor === 'input' ? 'Answer above to go on' : 'Ask about tasks, docs or mail'
  const stop = (busy || waitingFor) && onStop
  return (
    <View className="flex-row items-end gap-2 rounded-xl border border-border bg-card p-1.5 pl-3">
      <TextInput
        accessibilityLabel="Message the assistant"
        autoFocus={autoFocus}
        multiline
        value={text}
        editable={!waitingFor}
        onChangeText={setText}
        placeholder={placeholder}
        placeholderTextColor={colors.mutedForeground}
        selectionColor={colors.primary}
        keyboardAppearance={scheme}
        className="max-h-40 min-h-9 flex-1 py-1.5 font-noto text-[16px] leading-[24px] text-foreground"
      />
      <Pressable
        accessibilityRole="button"
        accessibilityLabel={stop ? 'Stop' : 'Send'}
        accessibilityState={{ disabled: stop ? false : !canSend }}
        disabled={stop ? false : !canSend}
        onPress={stop ? onStop : send}
        hitSlop={4}
        // a press answers at once: the button gives under the finger, as the web's scale(0.97)
        className={`size-9 items-center justify-center rounded-lg active:scale-95 ${stop ? 'bg-secondary' : 'bg-primary'} ${stop || canSend ? 'opacity-100' : 'opacity-50'}`}
      >
        <Icon name={stop ? 'square' : 'arrowUp'} size={18} color={stop ? colors.secondaryForeground : colors.primaryForeground} />
      </Pressable>
    </View>
  )
}
