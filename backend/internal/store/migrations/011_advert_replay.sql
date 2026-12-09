-- An advert first received over an hour before, sent again (ingest
-- AdvertReplay), as decided at reception. Rows before this column are not
-- replays: their "older" flag also caught late copies of adverts sent close
-- together.
ALTER TABLE adverts ADD COLUMN IF NOT EXISTS replay BOOLEAN NOT NULL DEFAULT false;
