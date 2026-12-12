import http
import os
import re
import sys

import requests
from requests.adapters import HTTPAdapter
from urllib3.util.retry import Retry

GITHUB_TOKEN = os.environ["GITHUB_TOKEN"]
KUBEVIRT_REPO = os.environ.get("GITHUB_REPOSITORY", "kubevirt/kubevirt")
PR_NUMBER = os.environ["PR_NUMBER"]
TARGET_PROJECT_URL = os.environ.get("TARGET_PROJECT_URL")
HEADERS = {
    "Authorization": f"token {GITHUB_TOKEN}",
    "Accept": "application/vnd.github.v3+json",
}
GRAPHQL_API_URL = "https://api.github.com/graphql"
_TRACKED_STATUSES = ("Tracked", "At risk")
_MAX_RETRIES = 3
# (connect, read) timeout in seconds. Without one, a stalled connection never
# surfaces an error, so urllib3 cannot retry it and the run - and its
# concurrency group - can hang indefinitely.
_REQUEST_TIMEOUT = (10, 30)


def _create_session():
    """
    Create a requests session that retries transient failures (connection
    errors, HTTP 429 and HTTP 5xx) with backoff, using urllib3's retry logic.

    Other 4xx responses are not retried because retrying them would not change
    the outcome. POST is retried as well, since the label and GraphQL calls are
    safe to repeat.
    """
    session = requests.Session()
    session.mount(
        "https://",
        HTTPAdapter(
            max_retries=Retry(
                total=_MAX_RETRIES,
                backoff_factor=1,
                status_forcelist=(
                    http.HTTPStatus.TOO_MANY_REQUESTS,
                    http.HTTPStatus.INTERNAL_SERVER_ERROR,
                    http.HTTPStatus.BAD_GATEWAY,
                    http.HTTPStatus.SERVICE_UNAVAILABLE,
                    http.HTTPStatus.GATEWAY_TIMEOUT,
                ),
                allowed_methods=frozenset({"GET", "POST", "DELETE"}),
                raise_on_status=False,
            )
        ),
    )
    return session


SESSION = _create_session()


_TRACKED_ISSUES_QUERY = """
    query($orgName: String!, $projectNumber: Int!, $cursor: String) {
      organization(login: $orgName) {
        projectV2(number: $projectNumber) {
          items(first: 100, after: $cursor) {
            nodes {
              id
              content {
                __typename
                ... on Issue {
                  number
                  repository {
                    nameWithOwner
                  }
                }
              }
              fieldValues(first: 20) {
                nodes {
                  __typename
                  ... on ProjectV2ItemFieldSingleSelectValue {
                    selected_option_name: name
                    field {
                      field_actual_typename: __typename
                      ... on ProjectV2SingleSelectField {
                          field_definition_id: id
                          field_definition_name: name
                      }
                    }
                  }
                }
              }
            }
            pageInfo {
              hasNextPage
              endCursor
            }
          }
        }
      }
    }
"""


def get_pr_details():
    """Fetch the kubevirt/kubevirt PR body."""
    url = f"https://api.github.com/repos/{KUBEVIRT_REPO}/pulls/{PR_NUMBER}"
    response = SESSION.get(url, headers=HEADERS, timeout=_REQUEST_TIMEOUT)
    response.raise_for_status()
    return response.json()["body"]


def extract_enhancements_references(pr_body):
    """Get the enhancements reference numbers from the PR."""
    # Regex to find enhancement issue/pull numbers
    pattern = (
        r"(?:https://github.com/)?kubevirt/enhancements/issues/(\d+)"
        r"|(?:kubevirt/)?enhancements#(\d+)"
    )
    matches = re.findall(pattern, pr_body)

    # Extract the first non-empty group from each match
    ref_numbers = {
        group[0] or group[1] for group in matches if group[0] or group[1]
    }
    return list(ref_numbers)


def add_label_to_pr():
    """Add the 'approved-vep' label to the kubevirt PR."""
    url = (
        f"https://api.github.com/repos/{KUBEVIRT_REPO}/issues/"
        f"{PR_NUMBER}/labels"
    )
    payload = {"labels": ["approved-vep"]}
    response = SESSION.post(url, headers=HEADERS, json=payload, timeout=_REQUEST_TIMEOUT)
    response.raise_for_status()

def remove_label_from_pr():
    """Remove the 'approved-vep' label from the kubevirt PR."""
    url = f"https://api.github.com/repos/{KUBEVIRT_REPO}/issues/{PR_NUMBER}/labels/approved-vep"
    response = SESSION.delete(url, headers=HEADERS, timeout=_REQUEST_TIMEOUT)
    if response.status_code not in (
        http.HTTPStatus.NO_CONTENT,
        http.HTTPStatus.NOT_FOUND,
    ):
        response.raise_for_status()

def parse_project_url(project_url):
    """
    Extract the project number from the GitHub project URL.
    For example: https://github.com/orgs/kubevirt/projects/15
    """
    match = re.match(
                r"https://github.com/orgs/kubevirt/projects/(\d+)",
                project_url)
    if match:
        return int(match.group(1))

    msg_part1 = f"Invalid project URL format for kubevirt org: {project_url}."
    msg_part2 = ("Expected format: https://github.com/orgs/kubevirt/"
                 "projects/PROJECT_NUMBER")
    raise ValueError(f"{msg_part1} {msg_part2}")


def execute_graphql_query(query, variables):
    """Execute a GraphQL query."""
    try:
        response = SESSION.post(
            GRAPHQL_API_URL,
            headers=HEADERS,
            json={"query": query, "variables": variables},
            timeout=_REQUEST_TIMEOUT,
        )
        response.raise_for_status()
        return response.json()
    except requests.exceptions.RequestException as e:
        print(f"GraphQL request failed: {e}")
        return None


def _is_item_field_tracked_status(field_value_node):
    """Checks if a specific field value node represents 'Status: Tracked'."""
    expected_node_type = "ProjectV2ItemFieldSingleSelectValue"
    if field_value_node.get("__typename") != expected_node_type:
        return False

    field_node = field_value_node.get("field", {})
    field_name = field_node.get("field_definition_name")
    option_name = field_value_node.get("selected_option_name")

    return field_name == "Status" and option_name in _TRACKED_STATUSES


def _check_item_fields_for_tracked_status(field_value_nodes):
    return any(_is_item_field_tracked_status(n) for n in field_value_nodes)


def _extract_issue_if_tracked(item_node):
    """
    Processes a single project item. Returns the issue number if it's a
    KubeVirt enhancement issue and is marked as 'Tracked'. Otherwise, None.
    """
    content = item_node.get("content")

    # Guard clauses for item validity
    if not content or content.get("__typename") != "Issue":
        return None

    repo_info = content.get("repository", {})
    if repo_info.get("nameWithOwner") != "kubevirt/enhancements":
        return None

    issue_number = content.get("number")
    if not issue_number:
        return None

    field_values_data = item_node.get("fieldValues", {})
    field_value_nodes = field_values_data.get("nodes", [])

    if _check_item_fields_for_tracked_status(field_value_nodes):
        return issue_number
    return None


def _process_page_items(nodes, tracked_issues_accumulator):
    """Processes all items from a single page and updates the accumulator."""
    for item_node in nodes:
        tracked_issue_number = _extract_issue_if_tracked(item_node)
        if tracked_issue_number is not None:
            tracked_issues_accumulator.add(tracked_issue_number)


def _extract_page_data_from_gql_result(result, project_number_for_logging):
    """
    Extracts item nodes and page info from a GraphQL query result.
    """
    if not result or "errors" in result:
        error_payload = result.get('errors') if result else 'No response'
        print(f"GraphQL query errors: {error_payload}")
        return None, None

    data = result.get("data", {})
    organization = data.get("organization", {})
    project_data = organization.get("projectV2", {})

    if not project_data or not project_data.get("items"):
        print(
            f"Warning: No items found for kubevirt project number "
            f"{project_number_for_logging} in GraphQL response."
        )
        return None, None

    items_data = project_data.get("items", {})
    nodes = items_data.get("nodes", [])
    page_info = items_data.get("pageInfo", {})
    return nodes, page_info


def get_tracked_enhancement_issues_from_project(project_number):
    """
    Get VEP issue numbers from kubevirt/enhancements that are tracked
    in the target project and are approved.

    A "Tracked" issue means that it is approved for the release.
    """
    tracked_issues = set()
    variables = {"orgName": "kubevirt", "projectNumber": project_number}
    has_next_page = True
    current_cursor = None

    print(
        f"Fetching items from project 'kubevirt/projects/{project_number}' "
        "to check for 'Status: Tracked'"
    )

    while has_next_page:
        variables["cursor"] = current_cursor
        result = execute_graphql_query(_TRACKED_ISSUES_QUERY, variables)

        if not result or "errors" in result:
            # A failed query must not be treated as "no tracked issues":
            # that would wrongly remove the approved-vep label (see #19465).
            print(
                "GraphQL query failed; leaving the 'approved-vep' label "
                "untouched."
            )
            return None

        nodes, page_info = _extract_page_data_from_gql_result(
                                result, project_number)

        if nodes is None or page_info is None:
            break

        _process_page_items(nodes, tracked_issues)

        has_next_page = page_info.get("hasNextPage", False)
        current_cursor = page_info.get("endCursor") if has_next_page else None

    return tracked_issues


def main():
    """Main execution function."""
    try:
        project_number = parse_project_url(TARGET_PROJECT_URL)
    except ValueError as e:
        print(f"Error parsing project URL '{TARGET_PROJECT_URL}':\n{e}")
        return

    pr_body = get_pr_details()
    if not pr_body:
        print("No PR body found.")
        return

    ref_numbers_str = extract_enhancements_references(pr_body)
    if not ref_numbers_str:
        print("No enhancements references found.")
        remove_label_from_pr()
        return

    ref_numbers = {int(num_str) for num_str in ref_numbers_str}
    print(
        f"Referenced KubeVirt Enhancement issue(s) in PR "
        f"{KUBEVIRT_REPO}/pulls/{PR_NUMBER}: {ref_numbers}"
    )

    tracked_issues_in_project = get_tracked_enhancement_issues_from_project(
        project_number
    )

    if tracked_issues_in_project is None:
        # The project query failed (e.g. transient GitHub API error). Leave
        # the label untouched and fail visibly instead of removing it.
        print(
            "Could not fetch tracked VEP issues from the project; "
            "leaving the 'approved-vep' label untouched."
        )
        sys.exit(1)

    matching_veps = ref_numbers & tracked_issues_in_project
    first_matching_vep = next(iter(matching_veps), None)

    if first_matching_vep is not None:
        print(
            f"Match: KubeVirt Enhancement issue #{first_matching_vep} "
            f"(referenced in this PR) is tracked in project "
            f"{TARGET_PROJECT_URL}."
        )
        print(
            f"This PR ({KUBEVIRT_REPO}/pulls/{PR_NUMBER}) is related to a VEP "
            "tracked for the current release."
        )
        add_label_to_pr()
    else:
        print(
            f"This PR ({KUBEVIRT_REPO}/pulls/{PR_NUMBER}) is not related to "
            f"any VEP issue currently tracked in project {TARGET_PROJECT_URL}."
        )
        remove_label_from_pr()


if __name__ == "__main__":
    main()
