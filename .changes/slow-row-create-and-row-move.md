---
type: fixed
---
Slow row create and row move in large databases

- A new or moved row takes a free place between its neighbours, so the other rows keep their positions
- Deleting a property removes its values 1,000 at a time, so other changes wait less for it
