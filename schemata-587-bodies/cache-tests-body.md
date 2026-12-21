Two `internal/cache` test changes that k3rn31 asked to move out of #611.

- `TestStoreFailsToWrite` took the `ab` directory for its second key. That is also the first key's own directory whenever that key's hash starts with `ab`, and then the first `Store` failed instead of the second. The test now picks a prefix the first key doesn't have.
- `TestPathFormsResolvesALinkOnTheWay` covers `pathForms` through a symbolic link in the path: a file that exists, one that doesn't, and a path with no link in it.

Tests only; no behaviour change.
