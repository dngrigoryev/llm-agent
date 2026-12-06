set -eu

project_dir=$(cd -- "$(dirname -- "$0")" && pwd)
exec docker compose --project-name lab1-litellm --file "$project_dir/compose.litellm.yaml" up
