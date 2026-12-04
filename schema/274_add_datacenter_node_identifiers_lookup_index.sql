-- SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
-- SPDX-License-Identifier: Apache-2.0

---- tern: disable-tx ----

-- A failed earlier attempt can leave an invalid index under this name.
DROP INDEX CONCURRENTLY IF EXISTS idx_datacenter_node_identifiers_system_lookup;

-- The system identifier filter semi-joins datacenter_nodes to
-- datacenter_node_identifiers by system_name and system_node_id. The primary
-- key leads with datacenter_node_id, so without this index the join scans
-- every identifier row per query.
CREATE INDEX CONCURRENTLY idx_datacenter_node_identifiers_system_lookup
    ON datacenter_node_identifiers (tenant_uuid, system_name, system_node_id);

---- create above / drop below ----

---- tern: disable-tx ----

DROP INDEX CONCURRENTLY IF EXISTS idx_datacenter_node_identifiers_system_lookup;
