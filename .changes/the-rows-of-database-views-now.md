---
type: changed
---
The rows of database views, now loaded in pages, so a database holds up to 50,000 rows and large databases open faster

- A database holds up to 50,000 rows, up from 5,000
- Table, list and gallery load more rows as you scroll; board columns load more cards with `Show more`; calendar and timeline load the dates on screen
- Search, footer calculations and the relation picker run on the server
- A sort on a text compares its first 64 characters; rows whose texts start the same keep the manual order
- Export, duplicate, CSV import and backup restore of a large database work in batches, so other changes do not wait for them. The rows of a duplicated database with more than 200 rows appear a few seconds after the copy
- In a database with more than 5,000 rows, a view that the server cannot run on its indexes, such as a sort on a formula that uses `today()`, shows why in place of its rows. While the database is indexed, the view says so and tries again when the server says to
- An edit of a row stores its formulas and rollups at once, so a view of a large database that sorts or filters by them shows the new value right away. A change to a related row reaches the rows that link to it a few seconds later
