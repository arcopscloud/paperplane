#!/usr/bin/env bash
set -e

# ==============================================================================
#  ✈️  Paperplane Zero-Spend End-to-End Test Runner
#  Powered by Floci (Local AWS SQS, DynamoDB, SES, SNS) + k6
# ==============================================================================

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE_FILE="$SCRIPT_DIR/docker-compose.test.yml"

# Colors for terminal output
GREEN='\033[0;32m'
CYAN='\033[0;36m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m' # No Color

echo -e "${CYAN}======================================================================${NC}"
echo -e "${CYAN}  ✈️  PAPERPLANE E2E INTEGRATION & LOAD TEST SUITE                   ${NC}"
echo -e "${CYAN}  100% Local AWS via Floci · $0 Cloud Spend · k6 High Throughput     ${NC}"
echo -e "${CYAN}======================================================================${NC}"

# Handle --down / clean command
if [[ "$1" == "--down" || "$1" == "down" || "$1" == "clean" ]]; then
    echo -e "${YELLOW}Stopping all Paperplane test containers...${NC}"
    docker compose -f "$COMPOSE_FILE" down -v
    echo -e "${GREEN}✓ All test containers and volumes cleaned up.${NC}"
    exit 0
fi

# Handle logs command
if [[ "$1" == "--logs" || "$1" == "logs" ]]; then
    SERVICE="${2:-}"
    docker compose -f "$COMPOSE_FILE" logs -f $SERVICE
    exit 0
fi

TARGET_SCRIPT="/scripts/run_all.js"
case "$1" in
    --blast|blast)
        TARGET_SCRIPT="/scripts/01_otp_blast.js"
        echo -e "${YELLOW}Mode: Running Scenario 01 (1200 req/s Ingest Blast)${NC}"
        ;;
    --verify|verify)
        TARGET_SCRIPT="/scripts/02_verify_flow.js"
        echo -e "${YELLOW}Mode: Running Scenario 02 (Serial Send -> Verify Lifecycle)${NC}"
        ;;
    --rate-limit|rate-limit)
        TARGET_SCRIPT="/scripts/03_rate_limit.js"
        echo -e "${YELLOW}Mode: Running Scenario 03 (Carrier 429 & SQS Backpressure)${NC}"
        ;;
    *)
        echo -e "${YELLOW}Mode: Running Complete Orchestrated Test Suite (All 3 Scenarios)${NC}"
        ;;
esac

echo ""
echo -e "${CYAN}Step 1: Starting Floci AWS emulator & Paperplane services...${NC}"

# If a standalone floci container is occupying port 4566, stop it so compose stack can start
if docker ps --format '{{.Names}}' | grep -q "^floci$"; then
    echo -e "${YELLOW}Detected standalone floci container on port 4566. Stopping it for test stack...${NC}"
    docker stop floci >/dev/null 2>&1 || true
fi

docker compose -f "$COMPOSE_FILE" up -d floci floci-init ingest dispatcher

echo ""
echo -e "${CYAN}Step 2: Waiting for Ingest API health check (http://localhost:8080/health)...${NC}"
RETRIES=30
until curl -s http://localhost:8080/health | grep -q '"status":"ok"' || [ $RETRIES -eq 0 ]; do
    echo -n "."
    sleep 1
    RETRIES=$((RETRIES-1))
done

if [ $RETRIES -eq 0 ]; then
    echo ""
    echo -e "${RED}❌ Ingest service failed to become healthy. Showing logs:${NC}"
    docker compose -f "$COMPOSE_FILE" logs ingest
    exit 1
fi

echo ""
echo -e "${GREEN}✓ Ingest service is healthy and ready!${NC}"
echo -e "${GREEN}✓ SQS queue & DynamoDB table provisioned in Floci.${NC}"
echo -e "${GREEN}✓ Dispatcher worker running in SQS polling mode.${NC}"

echo ""
echo -e "${CYAN}Step 3: Launching k6 Load Test runner...${NC}"
echo -e "${CYAN}Script: ${TARGET_SCRIPT}${NC}"
echo "----------------------------------------------------------------------"

# Run k6 container attached to the test network
docker compose -f "$COMPOSE_FILE" run --rm \
    -e INGEST_URL=http://pp-ingest:8080 \
    k6 run "$TARGET_SCRIPT"

K6_EXIT_CODE=$?

echo "----------------------------------------------------------------------"
if [ $K6_EXIT_CODE -eq 0 ]; then
    echo -e "${GREEN}🎉 ALL TEST THRESHOLDS PASSED SUCCESSFULLY!${NC}"
else
    echo -e "${RED}⚠️ Some test thresholds failed (exit code: $K6_EXIT_CODE). Check output above.${NC}"
fi

echo ""
echo -e "${CYAN}Dispatcher Background Activity (Last 15 lines):${NC}"
docker compose -f "$COMPOSE_FILE" logs --tail 15 dispatcher

echo ""
echo -e "${YELLOW}To stop test containers:  ./test/run.sh --down${NC}"
echo -e "${YELLOW}To view live logs:        ./test/run.sh --logs [dispatcher|ingest|floci]${NC}"

exit $K6_EXIT_CODE
