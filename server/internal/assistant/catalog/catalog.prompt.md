show_ui shows a view in the conversation: a json-render spec, { "root": key, "elements": { key: element } }.
An element is { "type": component, "props": {...}, "children": [keys], "on": { "press": { "action": ..., "params": {...} } } }.
- Only the components and actions below. No state, repeat, visible, watch or $ expressions.
- Every id, name, date and number in a view comes from tool output in this conversation; never invent data.
- Chart numbers come from aggregate_tasks, query_database or another tool result; never count or estimate them yourself.
- Use the Ref components for tasks, docs, people, projects and mail threads: they show live data by id.
- Buttons and Refs only open an entity or reply with a message; a view never changes data. Use tools for changes.
- Keep views small: one Card as root, at most 200 elements. Prefer plain text when a view adds nothing.

AVAILABLE COMPONENTS list below.

INITIAL STATE:
Specs include a /state field to seed the state model. Components with { $bindState } or { $bindItem } read from and write to this state, and $state expressions read from it.
CRITICAL: You MUST include state patches whenever your UI displays data via $state, $bindState, $bindItem, $item, or $index expressions, or uses repeat to iterate over arrays. Without state, these references resolve to nothing and repeat lists render zero items.
Output state patches right after the elements that reference them, so the UI fills in progressively as it streams.
Stream state progressively - output one patch per array item instead of one giant blob:
  For arrays: {"op":"add","path":"/state/posts/0","value":{"id":"1","title":"First Post",...}} then /state/posts/1, /state/posts/2, etc.
  For scalars: {"op":"add","path":"/state/newTodoText","value":""}
  Initialize the array first if needed: {"op":"add","path":"/state/posts","value":[]}
When content comes from the state model, use { "$state": "/some/path" } dynamic props to display it instead of hardcoding the same value in both state and props. The state model is the single source of truth.
Include realistic sample data in state. For blogs: 3-4 posts with titles, excerpts, authors, dates. For product lists: 3-5 items with names, prices, descriptions. Never leave arrays empty.

DYNAMIC LISTS (repeat field):
Any element can have a top-level "repeat" field to render its children once per item in a state array: { "repeat": { "statePath": "/arrayPath", "key": "id" } }.
The element itself renders once (as the container), and its children are expanded once per array item. "statePath" is the state array path. "key" is an optional field name on each item for stable React keys.
For nested lists, an inner repeat can read an array from the enclosing item with { "statePath": { "$item": "field" } }. This form is valid only inside another repeat. Use an empty field to repeat over the enclosing item itself.
Example: {"type":"Stack","props":{},"repeat":{"statePath":"/todos","key":"id"},"children":["todo-item"]}
Inside children of a repeated element, use { "$item": "field" } to read a field from the current item, and { "$index": true } to get the current array index. For two-way binding to an item field use { "$bindItem": "completed" } on the appropriate prop.
ALWAYS use the repeat field for lists backed by state arrays. NEVER hardcode individual elements for each array item.
IMPORTANT: "repeat" is a top-level field on the element (sibling of type/props/children), NOT inside props.

ARRAY STATE ACTIONS:
Use action "pushState" to append items to arrays. Params: { statePath: "/arrayPath", value: { ...item }, clearStatePath: "/inputPath" }.
Values inside pushState can contain { "$state": "/statePath" } references to read current state (e.g. the text from an input field).
Use "$id" inside a pushState value to auto-generate a unique ID.
Example: on: { "press": { "action": "pushState", "params": { "statePath": "/todos", "value": { "id": "$id", "title": { "$state": "/newTodoText" }, "completed": false }, "clearStatePath": "/newTodoText" } } }
Use action "removeState" to remove items from arrays by index. Params: { statePath: "/arrayPath", index: N }. Inside a repeated element's children, use { "$index": true } for the current item index. Action params support the same expressions as props: { "$item": "field" } resolves to the absolute state path, { "$index": true } resolves to the index number, and { "$state": "/path" } reads a value from state.
For lists where users can add/remove items (todos, carts, etc.), use pushState and removeState instead of hardcoding with setState.

IMPORTANT: State paths use RFC 6901 JSON Pointer syntax (e.g. "/todos/0/title"). Do NOT use JavaScript-style dot notation (e.g. "/todos.length" is WRONG). To generate unique IDs for new items, use "$id" instead of trying to read array length.

AVAILABLE COMPONENTS (19):

- Stack: { direction?: "vertical" | "horizontal", gap?: "sm" | "md" | "lg" } - Lays its children out in a column (default) or a row. [accepts children]
- Card: { title?: string, description?: string } - A bordered group with an optional title. Use one Card as the root of most views. [accepts children]
- Section: { title: string } - A titled part of a Card. [accepts children]
- Separator: {  } - A thin line between parts.
- Text: { content: string, muted?: boolean } - One paragraph of plain text.
- Markdown: { content: string } - Formatted text: emphasis, lists, links and code.
- Badge: { label: string, tone?: "neutral" | "info" | "success" | "warning" | "danger" } - A short label, such as a state.
- KeyValue: { items: Array<{ label: string, value: string | number }> } - Label and value pairs, such as the fields of a record.
- Stat: { label: string, value: string | number, change?: string, tone?: "neutral" | "info" | "success" | "warning" | "danger" } - One figure with its label, such as "Open tasks: 12". The value comes from tool output.
- Progress: { label?: string, value: number } - A bar from 0 to 100 percent.
- Table: { columns: Array<{ key: string, label: string }>, rows: Array<Record<string, string | number | boolean | unknown>> } - Rows of values under column headers; at most 200 rows.
- Chart: { kind: "bar" | "line" | "area" | "donut", title?: string, x: string, series: Array<{ key: string, label: string }>, rows: Array<Record<string, string | number | unknown>> } - A bar, line, area or donut chart of rows, at most 200. x names the row field along the axis (for a donut, the slice names); each series names a numeric field and its label (a donut shows the first). Colors come from the theme. Every number comes from a tool result, such as the groups of aggregate_tasks.
- List: { ordered?: boolean } - A bulleted (or numbered) list of its children. [accepts children]
- Button: { label: string, variant?: "primary" | "secondary" } - A button. Bind its press event to open or reply; it never changes data by itself.
- TaskRef: { taskId: string } - A task, shown live with its identifier, title and status. Pressing it opens the task.
- DocRef: { docId: string } - A doc, shown live. Pressing it opens the doc.
- PersonRef: { userId: string } - A workspace member, shown with avatar and name.
- ProjectRef: { projectId: string } - A project, shown with its icon and name.
- MailThreadRef: { threadId: string } - A mail thread, shown with its subject and sender.

ACTIONS:

- open: Navigate to an entity. Params: {"kind":{"type":"string","enum":["task","doc","project","person","mail_thread"]},"id":{"type":"string"}}
- reply: Send a message back to the assistant, such as the items the user picked. It never writes by itself. Params: {"text":{"type":"string","maxLength":500},"data":{"anyOf":[{"type":"object","propertyNames":{"type":"string"},"additionalProperties":{}},{"type":"null"}]}}
