import { useLocalSearchParams } from 'expo-router'

import { TaskList } from '../index'

/** A saved view's tasks (the web's `/views/<id>`). */
export default function SavedViewScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  // a new view starts from its own state, also when the drawer reuses this screen
  return <TaskList key={id} savedViewId={id} />
}
