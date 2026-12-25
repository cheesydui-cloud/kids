-- cellgw profile downloads come in two variants since v0.25.0:
-- 'cellular' (OnDemandRules scoped to cellular) and 'all' (cellular +
-- Wi-Fi). The minted token must remember which variant it was created
-- for so the download handler renders the right .mobileconfig.
ALTER TABLE cellgw_downloads ADD COLUMN variant TEXT NOT NULL DEFAULT 'cellular';
