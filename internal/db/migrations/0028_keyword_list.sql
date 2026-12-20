-- The platform's shared keyword list (contracts v1.3.0 to v1.5.0): the
-- Secret keyword-list, one "term<TAB>language[<TAB>group]" per line. Each
-- group is one keyword here (source 'list'), found again by list_group on
-- every import; each line adds a spelling with its language. The import
-- only adds: a term taken off the list stays (switch its keyword off to
-- stop matching it). Additions only; nothing others use changes.
ALTER TABLE keywords DROP CONSTRAINT keywords_source_check;
ALTER TABLE keywords ADD CONSTRAINT keywords_source_check
    CHECK (source IN ('seed', 'admin', 'suggestion', 'list'));
ALTER TABLE keywords ADD COLUMN list_group text UNIQUE;
