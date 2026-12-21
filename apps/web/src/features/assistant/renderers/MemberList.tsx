import { PersonRef } from '../refs'
import { Capped, Empty, ResultCard, itemsOf, rowClass, text, type RendererProps } from './shared'

export function MemberList({ output }: RendererProps) {
  const members = itemsOf(output)
  return (
    <ResultCard title={members.length === 1 ? '1 person' : `${members.length} people`}>
      {members.length ? <Capped items={members} limit={8} render={(member) => <div className={rowClass}><PersonRef id={text(member.user_id) || text(member.id)} /></div>} /> : <Empty>Nobody matches.</Empty>}
    </ResultCard>
  )
}
