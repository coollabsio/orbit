---
type: fixed
---
Slow row create, row move, row open and property delete in large databases

- A new or moved row takes a free place between its neighbours, so the other rows keep their positions. Only those neighbours are read
- Deleting a property removes its values 1,000 at a time, so other changes wait less for it. Search drops the deleted property's text from the rows a few seconds later, in the background
- A rollup reads only the rows that its relation links to, so opening or editing a row does not read the whole related database
