# Fixture for one-sentence-per-line. Headings are not split

<!-- both bullet styles and both emphasis styles are tested -->
<!-- markdownlint-disable MD004 MD049 -->

## Not split

A sentence that is wrapped
over two lines.
It uses v3.5.1 of the file `a. B` for e.g. Kubernetes, etc. Artifacts, or S3 vs. GCS (i.e. Google).
It costs approx. ten lines of Node.JS code.
See [the guide. Part two](https://example.com/a.html).

| Table     |
|-----------|
| One. Two. |

```text
Code block. Not prose.
```

## Split

How long to wait before a completed workflow is requeued.
This is an example.
`Code` can start a sentence.
Is it a question?
Yes!
*Emphasis ends here.*
**Bold starts here** (and brackets.)
[Links](https://example.com) too.
He said "stop."
Then he left.
"Why?"
(Nobody knows.)
_Set the envs._
Then restart the envs.
Done.

* A list item.
  It has two sentences.
    - A nested item.
      It has two as well.

1. A numbered item.
   It has two sentences.

> A quote.
> It has two sentences.

!!! Note "A title. Not split"
    An admonition.
    It has two sentences.
