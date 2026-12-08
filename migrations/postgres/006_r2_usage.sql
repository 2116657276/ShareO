CREATE TABLE IF NOT EXISTS public.r2_usage (
    endpoint text NOT NULL,
    bucket text NOT NULL,
    class_a_requests bigint NOT NULL,
    class_b_requests bigint NOT NULL,
    upload_bytes bigint NOT NULL,
    PRIMARY KEY (endpoint, bucket)
);
