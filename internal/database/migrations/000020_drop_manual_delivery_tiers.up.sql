ALTER TABLE branch_settings
    DROP COLUMN IF EXISTS base_delivery_fee_near,
    DROP COLUMN IF EXISTS base_delivery_fee_mid,
    DROP COLUMN IF EXISTS base_delivery_fee_far,
    DROP COLUMN IF EXISTS near_threshold_km,
    DROP COLUMN IF EXISTS mid_threshold_km,
    DROP COLUMN IF EXISTS free_delivery_threshold;
