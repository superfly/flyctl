package mpgutil

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// pgDump has the shape of pg_dump 17's plain-format output for one table.
const pgDump = `--
-- PostgreSQL database dump
--

\restrict enwEzmiC3Hs2SHorRxjUSo4uD2RBMd9eOh9pkvJsuhcnM9BF3nh0KL1C0H3CGb8

SET client_encoding = 'UTF8';
SELECT pg_catalog.set_config('search_path', '', false);

CREATE TABLE public.notes (
    id integer NOT NULL,
    body text
);

--
-- Data for Name: notes; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.notes (id, body) FROM stdin;
1	it's; -- not SQL
2	\N
\.


ALTER TABLE ONLY public.notes
    ADD CONSTRAINT notes_pkey PRIMARY KEY (id);

\unrestrict enwEzmiC3Hs2SHorRxjUSo4uD2RBMd9eOh9pkvJsuhcnM9BF3nh0KL1C0H3CGb8
`

func TestParseScriptPgDump(t *testing.T) {
	got, err := parseScript(pgDump)
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.True(t, got.hasCopy())

	require.False(t, got[0].copy)
	require.Contains(t, got[0].sql, "CREATE TABLE public.notes")
	require.NotContains(t, got[0].sql, `\restrict`)
	require.NotContains(t, got[0].sql, "COPY")

	// The comments before COPY stay with the SQL before it.
	require.True(t, got[1].copy)
	require.Equal(t, "COPY public.notes (id, body) FROM stdin;", got[1].sql)
	require.Equal(t, "1\tit's; -- not SQL\n2\t\\N\n", got[1].data)

	require.False(t, got[2].copy)
	require.Contains(t, got[2].sql, "ADD CONSTRAINT notes_pkey")
	require.NotContains(t, got[2].sql, `\unrestrict`)
}

func TestParseScriptCopy(t *testing.T) {
	// Several blocks, an empty one, CRLF line ends, no SQL around them.
	got, err := parseScript("copy a from stdin;\r\n1\r\n\\.\r\nCOPY b (x)\n  FROM STDIN WITH (FORMAT csv);\n\\.\n")
	require.NoError(t, err)
	require.Equal(t, script{
		{sql: "copy a from stdin;", copy: true, data: "1\r\n"},
		{sql: "COPY b (x)\n  FROM STDIN WITH (FORMAT csv);", copy: true, data: ""},
	}, got)

	// The last line may be \. with no newline after it.
	got, err = parseScript("copy a from stdin;\n1\n\\.")
	require.NoError(t, err)
	require.Equal(t, script{{sql: "copy a from stdin;", copy: true, data: "1\n"}}, got)

	// A \. that isn't alone on its line doesn't end the rows.
	_, err = parseScript("select 1;\ncopy a from stdin;\n1\n \\.x\n")
	require.ErrorContains(t, err, "line 3: the COPY ... FROM STDIN rows starting here have no closing line")

	// Without rows on the following lines, COPY FROM STDIN still needs psql.
	for _, sql := range []string{"copy a from stdin;", "copy a from stdin; select 1", "copy a from stdin"} {
		_, err = parseScript(sql)
		require.ErrorContains(t, err, "need psql installed", sql)
	}

	// Meta-commands after the rows are still rejected, on the script's line.
	_, err = parseScript("copy a from stdin;\n\\N\n\\.\n\\i other.sql\n")
	require.ErrorContains(t, err, "line 4: `\\i other.sql` is a psql meta-command")

	// "from stdin" in a string isn't a COPY FROM STDIN.
	got, err = parseScript("copy a from '/tmp/from stdin;';\nselect 1;\n")
	require.NoError(t, err)
	require.False(t, got.hasCopy())

	// \restrict right before COPY, as in a data-only dump, is dropped too.
	got, err = parseScript("\\restrict k\nCOPY t FROM stdin;\n1\n\\.\n\\unrestrict k\n")
	require.NoError(t, err)
	require.Equal(t, script{{sql: "COPY t FROM stdin;", copy: true, data: "1\n"}}, got)

	// Blanking \restrict keeps the end of a string from the line before.
	got, err = parseScript("select 'a\n' \\restrict k\nselect 1;\n")
	require.NoError(t, err)
	require.Equal(t, script{{sql: "select 'a\n'            \nselect 1;\n"}}, got)

	// Line numbers count from the start of the file, past earlier rows.
	_, err = parseScript("copy a from stdin;\n1\n2\n\\.\nselect 1;\n\\d x\n")
	require.ErrorContains(t, err, "line 6: `\\d x` is a psql meta-command")

	// \restrict alone is dropped; the script stays one query.
	got, err = parseScript("\\restrict abc\nselect 1;\n")
	require.NoError(t, err)
	require.Equal(t, script{{sql: "             \nselect 1;\n"}}, got)
}
