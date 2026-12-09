# Content save results

Post and page saves allow partial persistence on backends that cannot provide an
interactive transaction. The post row is written first. Category links, tag links,
SEO metadata, and the optional revision are then attempted independently. A failure
in one follow-up write does not skip the others or cache invalidation.

`PostService.Create` and `PostService.Update` return a
`*content.PartialPostSaveError` when the post row was saved but a follow-up write or
the final reload failed. Its `PostID` identifies the saved resource, even if the
returned `*Post` is nil because the reload failed. Callers should use `errors.As`
to distinguish this result from a failure before persistence. Do not retry
`Create` for a partial result; update the saved resource instead.

The admin UI displays the partial-save error and returns to the saved resource's
editor. The REST API returns HTTP 201 for creation or HTTP 200 for update, with
the usual `data` field plus:

```json
{
  "data": null,
  "saved_id": "the-saved-post-id",
  "warnings": ["Content saved (...), but some related data could not be saved or loaded: ..."]
}
```

`data` contains the reloaded post when available; it is null if the reload failed.
Clients should show the warnings and use `saved_id` for subsequent reads or updates.
An error before the post row is saved retains the ordinary error response.

The WordPress importer counts partially saved posts as imported, includes the
warning in its report, and records their external IDs for duplicate detection on
the next import. Partial-save handling does not provide rollback or automatic
repair of failed related writes.
