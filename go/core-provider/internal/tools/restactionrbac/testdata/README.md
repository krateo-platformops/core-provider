unresolved-reasons.json is go/snowplow/api/rbac/unresolved-reasons.json of krateo-platformops/snowplow
at tag 1.12.82 (restactionrbac.ContractSnowplowTag), vendored verbatim:

    gh api "repos/krateo-platformops/snowplow/contents/go/snowplow/api/rbac/unresolved-reasons.json?ref=1.12.82" --jq .content | base64 -d

To bump: change ContractSnowplowTag, re-run the command with the new tag, and fix whatever
TestUnresolvedReasonsCoverTheVendoredContract names.
