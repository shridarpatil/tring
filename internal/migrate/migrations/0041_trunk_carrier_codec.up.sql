-- Codec on a trunk's carrier leg (was TRING_CARRIER_CODEC, one setting for
-- every trunk). g729 and amr cut each call to about a third of G.711's
-- bandwidth, G.711 stays the fallback; FreeSWITCH transcodes to G.711 for
-- Tring. g729 needs the FreeSWITCH image built with --target g729.
ALTER TABLE trunks
    ADD COLUMN carrier_codec TEXT NOT NULL DEFAULT 'g711'
        CHECK (carrier_codec IN ('g711', 'g729', 'amr'));
