use orbit_domain::{Policy, WorkspaceRole};
use std::collections::BTreeMap;
use utoipa::openapi::extensions::ExtensionsBuilder;
use utoipa::openapi::path::{ParameterBuilder, ParameterIn};
use utoipa::openapi::schema::{ObjectBuilder, Type};
use utoipa::openapi::security::{ApiKey, ApiKeyValue, SecurityRequirement, SecurityScheme};
use utoipa::openapi::{Content, OpenApi as OpenApiDocument, Ref, RefOr, Required, ResponseBuilder};
use utoipa::{Modify, OpenApi};

pub const CONTRACT_ID: &str = "orbit-api-v1";

#[derive(OpenApi)]
#[openapi(
    info(title = "Orbit API", version = "orbit-api-v1"),
    components(schemas(
        orbit_platform::Problem,
        orbit_platform::ConflictMetadata,
        crate::task_routes::ProblemBody,
        crate::github::pulls::PullFilter,
        crate::workspace_routes::ProblemBody,
        crate::attachment_routes::AttachmentProblem,
        crate::repositories::task_filter::FilterGroup,
        crate::repositories::databases::ButtonConfig
    )),
    modifiers(&ProblemDetails),
    paths(
        crate::auth_routes::setup_status,
        crate::auth_routes::setup_complete,
        crate::auth_routes::login,
        crate::auth_routes::logout,
        crate::auth_routes::me,
        crate::auth_routes::socket_ticket,
        crate::auth_routes::update_me,
        crate::auth_routes::account::delete_account,
        crate::auth_routes::account::request_email_change,
        crate::auth_routes::account::confirm_email_change,
        crate::auth_routes::put_status,
        crate::auth_routes::push::get_push_key,
        crate::auth_routes::push::list_push_subscriptions,
        crate::auth_routes::push::create_push_subscription,
        crate::auth_routes::push::delete_push_subscription,
        crate::auth_routes::push::list_apns_devices,
        crate::auth_routes::push::create_apns_device,
        crate::auth_routes::push::delete_apns_device,
        crate::auth_routes::push::list_fcm_devices,
        crate::auth_routes::push::create_fcm_device,
        crate::auth_routes::push::delete_fcm_device,
        crate::auth_routes::push::send_test_push,
        crate::auth_routes::push::get_notification_preferences,
        crate::auth_routes::push::put_notification_preferences,
        crate::auth_routes::get_shortcuts,
        crate::auth_routes::put_shortcuts,
        crate::auth_routes::upload_avatar,
        crate::auth_routes::remove_avatar,
        crate::auth_routes::user_avatar,
        crate::auth_routes::change_password,
        crate::auth_routes::recovery_request,
        crate::auth_routes::auth_options,
        crate::auth_routes::registration_request,
        crate::auth_routes::registration_complete,
        crate::auth_routes::recovery_complete,
        crate::auth_routes::list_sessions,
        crate::auth_routes::revoke_session,
        crate::auth_routes::two_factor::login_second_factor,
        crate::auth_routes::two_factor::get_two_factor,
        crate::auth_routes::two_factor::setup_totp,
        crate::auth_routes::two_factor::enable_totp,
        crate::auth_routes::two_factor::disable_two_factor,
        crate::auth_routes::two_factor::regenerate_recovery_codes,
        crate::auth_routes::passkeys::list_passkeys,
        crate::auth_routes::passkeys::start_passkey_registration,
        crate::auth_routes::passkeys::finish_passkey_registration,
        crate::auth_routes::passkeys::delete_passkey,
        crate::auth_routes::passkeys::start_passkey_login,
        crate::auth_routes::passkeys::finish_passkey_login,
        crate::auth_routes::passkeys::start_app_passkey_sign_in,
        crate::auth_routes::passkeys::finish_app_passkey_sign_in,
        crate::auth_routes::providers::start_provider_sign_in,
        crate::auth_routes::providers::provider_callback,
        crate::auth_routes::providers::exchange_provider_sign_in,
        crate::auth_routes::providers::link_provider_sign_in,
        crate::auth_routes::providers::list_connected_accounts,
        crate::auth_routes::providers::disconnect_connected_account,
        crate::workspace_routes::create_workspace,
        crate::workspace_routes::list_workspaces,
        crate::workspace_routes::get_workspace,
        crate::workspace_routes::get_workspace_storage,
        crate::workspace_routes::delete_storage_file,
        crate::workspace_routes::get_workspace_bucket,
        crate::workspace_routes::save_workspace_bucket,
        crate::workspace_routes::remove_workspace_bucket,
        crate::workspace_routes::rename_workspace,
        crate::workspace_routes::set_task_properties,
        crate::workspace_routes::list_members,
        crate::workspace_routes::get_member_profile,
        crate::workspace_routes::put_member_note,
        crate::workspace_routes::change_member_role,
        crate::workspace_routes::set_member_custom_role,
        crate::workspace_routes::list_roles,
        crate::workspace_routes::list_project_grants,
        crate::workspace_routes::set_project_grant,
        crate::workspace_routes::revoke_project_grant,
        crate::workspace_routes::create_role,
        crate::workspace_routes::update_role,
        crate::workspace_routes::delete_role,
        crate::workspace_routes::remove_member,
        crate::workspace_routes::transfer_ownership,
        crate::workspace_routes::create_invitation,
        crate::workspace_routes::list_invitations,
        crate::workspace_routes::revoke_invitation,
        crate::workspace_routes::accept_invitation,
        crate::workspace_routes::preview_invitation,
        crate::workspace_routes::delete_workspace,
        crate::workspace_routes::restore_workspace,
        crate::workspace_routes::list_trash,
        crate::workspace_routes::list_audit,
        crate::workspace_routes::list_api_tokens,
        crate::workspace_routes::create_api_token,
        crate::workspace_routes::revoke_api_token,
        crate::workspace_routes::list_admin_users,
        crate::workspace_routes::get_admin_user_summary,
        crate::workspace_routes::get_update_status,
        crate::workspace_routes::get_instance_settings,
        crate::workspace_routes::set_registration,
        crate::workspace_routes::set_oidc_provision,
        crate::workspace_routes::set_custom_page_policy,
        crate::workspace_routes::save_smtp,
        crate::workspace_routes::remove_smtp,
        crate::workspace_routes::send_test_email,
        crate::workspace_routes::save_s3,
        crate::workspace_routes::remove_s3,
        crate::workspace_routes::save_sign_in_provider,
        crate::workspace_routes::remove_sign_in_provider,
        crate::workspace_routes::save_storage_options,
        crate::workspace_routes::save_limits,
        crate::workspace_routes::get_job_limits,
        crate::workspace_routes::save_job_limits,
        crate::workspace_routes::start_image_compression,
        crate::workspace_routes::set_account_suspension,
        crate::workspace_routes::create_recovery_link,
        crate::workspace_routes::reset_two_factor,
        crate::workspace_routes::change_user_email,
        crate::workspace_routes::set_instance_admin,
        crate::workspace_routes::list_global_audit,
        crate::workspace_routes::export_global_audit,
        crate::workspace_routes::create_backup,
        crate::workspace_routes::list_backups,
        crate::workspace_routes::download_backup,
        crate::workspace_routes::delete_backup,
        crate::backup_item_routes::list_backup_workspaces,
        crate::backup_item_routes::list_backup_items,
        crate::backup_item_routes::restore_backup_item,
        crate::public_api::me,
        crate::public_api::projects,
        crate::public_api::create_project,
        crate::public_api::setup::update_project,
        crate::public_api::setup::create_status,
        crate::public_api::setup::update_status,
        crate::public_api::setup::create_label,
        crate::public_api::setup::update_label,
        crate::public_api::plan::delete_status,
        crate::public_api::plan::delete_label,
        crate::public_api::plan::create_milestone,
        crate::public_api::plan::update_milestone,
        crate::public_api::plan::delete_milestone,
        crate::public_api::plan::create_cycle,
        crate::public_api::plan::update_cycle,
        crate::public_api::plan::delete_cycle,
        crate::public_api::statuses,
        crate::public_api::labels,
        crate::public_api::milestones,
        crate::public_api::cycles,
        crate::public_api::members,
        crate::public_api::context::teamspaces,
        crate::public_api::list_tasks,
        crate::public_api::get_task,
        crate::public_api::create_task,
        crate::public_api::update_task,
        crate::public_api::delete_task,
        crate::public_api::comments,
        crate::public_api::create_comment,
        crate::public_api::comments::update_comment,
        crate::public_api::comments::delete_comment,
        crate::public_api::context::task_activity,
        crate::public_api::trash::task_trash,
        crate::public_api::trash::trashed_task,
        crate::public_api::trash::restore_task,
        crate::public_api::relations::relations,
        crate::public_api::relations::create_relation,
        crate::public_api::relations::delete_relation,
        crate::public_api::time_entries::time_entries,
        crate::public_api::time_entries::log_time,
        crate::public_api::time_entries::update_time_entry,
        crate::public_api::time_entries::delete_time_entry,
        crate::public_api::docs,
        crate::public_api::doc,
        crate::public_api::create_doc,
        crate::public_api::update_doc,
        crate::public_api::delete_doc,
        crate::public_api::move_doc,
        crate::public_api::doc_versions,
        crate::public_api::doc_version,
        crate::public_api::comments::doc_comments,
        crate::public_api::comments::create_doc_comment,
        crate::public_api::trash::doc_trash,
        crate::public_api::trash::restore_doc,
        crate::public_api::databases::database,
        crate::public_api::databases::query_database,
        crate::public_api::databases::create_row,
        crate::public_api::databases::update_row,
        crate::public_api::databases::trash_rows,
        crate::public_api::databases::create_property,
        crate::public_api::databases::update_property,
        crate::public_api::databases::delete_property,
        crate::public_api::database_views::create_database,
        crate::public_api::database_views::views,
        crate::public_api::database_views::view,
        crate::public_api::database_views::create_view,
        crate::public_api::database_views::update_view,
        crate::public_api::database_views::delete_view,
        crate::public_api::database_views::create_link,
        crate::public_api::database_views::delete_link,
        crate::public_api::chat::conversations,
        crate::public_api::chat::messages,
        crate::public_api::chat::thread,
        crate::public_api::chat::search,
        crate::public_api::mail::mailboxes,
        crate::public_api::mail::threads,
        crate::public_api::mail::thread,
        crate::public_api::mail::update_thread,
        crate::public_api::mail::update_threads,
        crate::public_api::mail::search,
        crate::public_api::mail::counts,
        crate::public_api::mail::attachment,
        crate::public_api::mail::drafts,
        crate::public_api::mail::create_draft,
        crate::public_api::mail::draft,
        crate::public_api::mail::update_draft,
        crate::public_api::mail::delete_draft,
        crate::public_api::mail::check_draft,
        crate::public_api::mail::send_draft,
        crate::public_api::mail::upload_draft_file,
        crate::public_api::mail::update_draft_file,
        crate::public_api::mail::delete_draft_file,
        crate::public_api::mail::outbound,
        crate::public_api::mail::cancel_outbound,
        crate::public_api::mail::labels,
        crate::public_api::mail::create_label,
        crate::public_api::mail::update_label,
        crate::public_api::mail::delete_label,
        crate::public_api::mail::contacts,
        crate::public_api::mail::from_addresses,
        crate::public_api::mail::signature,
        crate::public_api::mail::put_signature,
        crate::public_api::mail::delete_signature,
        crate::public_api::mail::snippets,
        crate::public_api::mail::create_snippet,
        crate::public_api::mail::update_snippet,
        crate::public_api::mail::delete_snippet,
        crate::public_api::mail::settings,
        crate::public_api::mail::put_settings,
        crate::public_api::mail::vacation,
        crate::public_api::mail::put_vacation,
        // public_api::projects
        crate::public_api::projects::bulk_update_tasks,
        crate::public_api::projects::reorder_tasks,
        crate::public_api::projects::github_links,
        crate::public_api::projects::empty_task_trash,
        crate::public_api::projects::project_trash,
        crate::public_api::projects::trashed_project,
        crate::public_api::projects::delete_project,
        crate::public_api::projects::restore_project,
        crate::public_api::projects::purge_project,
        crate::public_api::projects::project_members,
        crate::public_api::projects::add_project_member,
        crate::public_api::projects::remove_project_member,
        crate::public_api::projects::reorder_statuses,
        crate::public_api::projects::reorder_milestones,
        crate::public_api::projects::move_unfinished,
        // public_api::doc_actions
        crate::public_api::doc_actions::search_docs,
        crate::public_api::doc_actions::recent_docs,
        crate::public_api::doc_actions::favorite_docs,
        crate::public_api::doc_actions::add_favorite_doc,
        crate::public_api::doc_actions::remove_favorite_doc,
        crate::public_api::doc_actions::move_favorite_doc,
        crate::public_api::doc_actions::doc_descendants,
        crate::public_api::doc_actions::duplicate_doc,
        crate::public_api::doc_actions::lock_doc,
        crate::public_api::doc_actions::restore_doc_version,
        crate::public_api::doc_actions::purge_doc,
        crate::public_api::doc_actions::empty_doc_trash,
        crate::public_api::doc_actions::create_teamspace,
        crate::public_api::doc_actions::update_teamspace,
        crate::public_api::doc_actions::delete_teamspace,
        crate::public_api::doc_actions::move_teamspace,
        crate::public_api::doc_actions::update_doc_comment,
        crate::public_api::doc_actions::delete_doc_comment,
        crate::public_api::doc_actions::resolve_doc_thread,
        crate::public_api::doc_actions::reopen_doc_thread,
        crate::public_api::doc_actions::delete_doc_thread,
        // public_api::database_actions
        crate::public_api::database_actions::move_row,
        crate::public_api::database_actions::create_template,
        crate::public_api::database_actions::update_template,
        crate::public_api::database_actions::delete_template,
        crate::public_api::database_actions::preview_formula,
        crate::public_api::notifications::notifications,
        crate::public_api::notifications::read_notification,
        crate::public_api::notifications::read_all_notifications,
        crate::public_api::views::views,
        crate::public_api::views::create_view,
        crate::public_api::views::get_view,
        crate::public_api::views::update_view,
        crate::public_api::views::delete_view,
        crate::public_api::views::favorite_view,
        crate::public_api::views::unfavorite_view,
        crate::public_api::views::reorder_view_favorites,
        crate::public_api::fields::task_fields,
        crate::public_api::fields::create_task_field,
        crate::public_api::fields::update_task_field,
        crate::public_api::fields::delete_task_field,
        crate::public_api::fields::project_task_fields,
        crate::public_api::fields::set_project_task_fields,
        crate::public_api::fields::task_field_values,
        crate::public_api::fields::set_task_field_value,
        crate::public_api::files::task_attachments,
        crate::public_api::files::upload_task_attachment,
        crate::public_api::files::delete_task_attachment,
        crate::public_api::files::download_task_attachment,
        crate::public_api::files::comment_attachments,
        crate::public_api::files::upload_comment_attachment,
        crate::public_api::files::delete_comment_attachment,
        crate::public_api::files::download_comment_attachment,
        crate::public_api::files::upload_doc_file,
        crate::public_api::files::download_doc_file,
        crate::public_api::create_export,
        crate::public_api::get_export,
        crate::public_api::download_export,
        crate::integration_routes::create_discord_event,
        crate::integration_routes::github_webhook,
        crate::integration_routes::github_manifest_callback,
        crate::integration_routes::github_workspace_settings,
        crate::integration_routes::github_project_settings,
        crate::integration_routes::save_github_project_connection,
        crate::integration_routes::delete_github_project_connection,
        crate::integration_routes::start_github_manifest,
        crate::integration_routes::save_github_app_client,
        crate::github_user_routes::github_connection,
        crate::github_user_routes::start_github_connection,
        crate::github_user_routes::delete_github_connection,
        crate::github_user_routes::github_connection_callback,
        crate::github_user_routes::finish_github_connection,
        crate::github_pull_routes::list_github_project_pulls,
        crate::github_pull_routes::get_github_pull,
        crate::github_pull_routes::list_github_pull_files,
        crate::github_pull_routes::get_github_pull_contents,
        crate::github_pull_routes::list_github_pull_threads,
        crate::github_pull_routes::list_github_pull_conversation,
        crate::github_pull_routes::get_github_pull_merge_base,
        crate::github_pull_routes::create_github_review_comment,
        crate::github_pull_routes::update_github_review_comment,
        crate::github_pull_routes::delete_github_review_comment,
        crate::github_pull_routes::reply_github_review_thread,
        crate::github_pull_routes::resolve_github_review_thread,
        crate::github_pull_routes::unresolve_github_review_thread,
        crate::github_pull_routes::submit_github_review,
        crate::github_pull_routes::discard_github_review,
        crate::github_pull_routes::merge_github_pull,
        crate::github_pull_routes::delete_github_pull_branch,
        crate::github_pull_routes::mark_github_file_viewed,
        crate::github_pull_routes::unmark_github_file_viewed,
        crate::task_routes::list_projects,
        crate::task_routes::create_project,
        crate::task_routes::update_project,
        crate::task_routes::delete_project,
        crate::task_routes::list_project_members,
        crate::task_routes::add_project_member,
        crate::task_routes::remove_project_member,
        crate::task_routes::restore_project,
        crate::task_routes::list_project_trash,
        crate::task_routes::purge_project,
        crate::task_routes::get_trashed_project,
        crate::task_routes::list_trashed_project_tasks,
        crate::project_icon_routes::upload_project_icon,
        crate::project_icon_routes::remove_project_icon,
        crate::project_icon_routes::project_icon,
        crate::task_routes::list_statuses,
        crate::task_routes::create_status,
        crate::task_routes::update_status,
        crate::task_routes::delete_status,
        crate::task_routes::reorder_statuses,
        crate::task_routes::list_labels,
        crate::task_routes::list_project_labels,
        crate::task_routes::create_label,
        crate::task_routes::update_label,
        crate::task_routes::delete_label,
        crate::task_routes::list_milestones,
        crate::task_routes::create_milestone,
        crate::task_routes::update_milestone,
        crate::task_routes::delete_milestone,
        crate::task_routes::reorder_milestones,
        crate::task_field_routes::list_task_fields,
        crate::task_field_routes::create_task_field,
        crate::task_field_routes::update_task_field,
        crate::task_field_routes::delete_task_field,
        crate::task_field_routes::list_project_task_fields,
        crate::task_field_routes::set_project_task_fields,
        crate::task_field_routes::list_task_field_values,
        crate::task_field_routes::set_task_field_value,
        crate::task_routes::list_cycles,
        crate::task_routes::create_cycle,
        crate::task_routes::update_cycle,
        crate::task_routes::delete_cycle,
        crate::task_routes::move_unfinished_cycle_tasks,
        crate::task_routes::list_tasks,
        crate::task_routes::query_tasks,
        crate::task_routes::get_task,
        crate::task_routes::list_task_relations,
        crate::task_routes::create_task_relation,
        crate::task_routes::delete_task_relation,
        crate::task_routes::list_time_entries,
        crate::task_routes::create_time_entry,
        crate::task_routes::update_time_entry,
        crate::task_routes::delete_time_entry,
        crate::task_routes::list_github_links,
        crate::task_routes::list_task_activity,
        crate::task_routes::create_task,
        crate::task_routes::update_task,
        crate::task_routes::bulk_tasks,
        crate::task_routes::reorder_tasks,
        crate::task_routes::delete_task,
        crate::task_routes::restore_task,
        crate::task_routes::list_task_trash,
        crate::task_routes::empty_task_trash,
        crate::task_routes::get_trashed_task,
        crate::task_routes::purge_task,
        crate::task_routes::list_comments,
        crate::task_routes::create_comment,
        crate::task_routes::update_comment,
        crate::task_routes::delete_comment,
        crate::task_routes::list_notifications,
        crate::task_routes::read_notification,
        crate::task_routes::read_all_notifications,
        crate::view_routes::list_views,
        crate::view_routes::create_view,
        crate::view_routes::get_view,
        crate::view_routes::update_view,
        crate::view_routes::delete_view,
        crate::view_routes::favorite_view,
        crate::view_routes::unfavorite_view,
        crate::view_routes::reorder_view_favorites,
        crate::view_routes::get_view_preference,
        crate::view_routes::put_view_preference,
        crate::view_routes::get_project_order,
        crate::view_routes::put_project_order,
        crate::attachment_routes::list_task_attachments,
        crate::attachment_routes::list_comment_attachments,
        crate::attachment_routes::upload_task_attachments,
        crate::attachment_routes::upload_comment_attachments,
        crate::attachment_routes::create_attachment_comment,
        crate::attachment_routes::delete_task_attachment,
        crate::attachment_routes::delete_comment_attachment,
        crate::attachment_routes::download_task_attachment,
        crate::attachment_routes::download_comment_attachment,
        crate::page_routes::list_pages,
        crate::page_routes::create_page,
        crate::page_routes::get_page,
        crate::page_routes::update_page,
        crate::page_routes::move_page,
        crate::page_routes::delete_page,
        crate::page_routes::restore_page,
        crate::page_routes::list_page_trash,
        crate::page_routes::get_trashed_page,
        crate::page_routes::purge_page,
        crate::page_routes::empty_page_trash,
        crate::page_routes::duplicate_page,
        crate::page_routes::search_pages,
        crate::page_routes::list_page_descendants,
        crate::page_routes::list_page_favorites,
        crate::page_routes::add_page_favorite,
        crate::page_routes::remove_page_favorite,
        crate::page_routes::move_page_favorite,
        crate::page_routes::list_page_versions,
        crate::page_routes::get_page_version,
        crate::page_routes::restore_page_version,
        crate::page_routes::set_page_lock,
        crate::page_routes::record_page_visit,
        crate::page_routes::list_recent_pages,
        crate::database_routes::get_database,
        crate::database_routes::create_database_property,
        crate::database_routes::update_database_property,
        crate::database_routes::delete_database_property,
        crate::database_routes::create_database_link,
        crate::database_routes::delete_database_link,
        crate::database_routes::create_database_view,
        crate::database_routes::update_database_view,
        crate::database_routes::delete_database_view,
        crate::database_routes::create_database_row,
        crate::database_routes::update_database_row_values,
        crate::database_routes::trash_database_rows,
        crate::database_routes::move_database_row,
        crate::database_routes::buttons::press_database_button,
        crate::database_routes::import::import_database_csv,
        crate::database_routes::forms::submit_database_form,
        crate::database_routes::formula::preview_database_formula,
        crate::database_routes::import::create_database_from_csv,
        crate::database_routes::templates::create_database_template,
        crate::database_routes::templates::update_database_template,
        crate::database_routes::templates::delete_database_template,
        crate::page_file_routes::upload_page_file,
        crate::page_file_routes::download_page_file,
        crate::page_comment_routes::list_page_threads,
        crate::page_comment_routes::create_page_thread,
        crate::page_comment_routes::delete_page_thread,
        crate::page_comment_routes::create_page_comment,
        crate::page_comment_routes::update_page_comment,
        crate::page_comment_routes::delete_page_comment,
        crate::page_comment_routes::resolve_page_thread,
        crate::page_comment_routes::reopen_page_thread,
        crate::export_routes::export_page,
        crate::workspace_export_routes::create_workspace_export,
        crate::workspace_export_routes::list_workspace_exports,
        crate::workspace_export_routes::download_workspace_export,
        crate::billing::routes::get_account_trial,
        crate::billing::routes::get_billing,
        crate::billing::routes::billing_checkout,
        crate::billing::routes::billing_portal,
        crate::billing::routes::stripe_webhook,
        crate::teamspace_routes::list_teamspaces,
        crate::teamspace_routes::create_teamspace,
        crate::teamspace_routes::update_teamspace,
        crate::teamspace_routes::delete_teamspace,
        crate::teamspace_routes::move_teamspace,
        crate::custom_page_routes::list_custom_pages,
        crate::custom_page_routes::create_custom_page,
        crate::custom_page_routes::update_custom_page,
        crate::custom_page_routes::delete_custom_page,
        crate::import_routes::create_notion_import,
        crate::import_routes::list_notion_imports,
        crate::import_routes::get_notion_import,
        crate::import_routes::start_notion_import,
        crate::import_routes::cancel_notion_import,
        crate::asana_import_routes::create_asana_import,
        crate::asana_import_routes::list_asana_imports,
        crate::asana_import_routes::get_asana_import,
        crate::asana_import_routes::start_asana_import,
        crate::asana_import_routes::cancel_asana_import,
        crate::linear_import_routes::create_linear_import,
        crate::linear_import_routes::list_linear_imports,
        crate::linear_import_routes::get_linear_import,
        crate::linear_import_routes::start_linear_import,
        crate::linear_import_routes::cancel_linear_import,
        crate::trello_import_routes::create_trello_import,
        crate::trello_import_routes::list_trello_imports,
        crate::trello_import_routes::get_trello_import,
        crate::trello_import_routes::start_trello_import,
        crate::trello_import_routes::cancel_trello_import,
        crate::obsidian_import_routes::create_obsidian_import,
        crate::obsidian_import_routes::list_obsidian_imports,
        crate::obsidian_import_routes::get_obsidian_import,
        crate::obsidian_import_routes::start_obsidian_import,
        crate::obsidian_import_routes::cancel_obsidian_import,
        crate::import_people_routes::list_import_people,
        crate::import_people_routes::update_import_person,
        crate::orbit_import_routes::create_orbit_import,
        crate::orbit_import_routes::upload_orbit_import,
        crate::orbit_import_routes::list_orbit_imports,
        crate::orbit_import_routes::get_orbit_import,
        crate::orbit_import_routes::start_orbit_import,
        crate::orbit_import_routes::cancel_orbit_import,
        crate::chat_routes::conversations::list_chat_conversations,
        crate::chat_routes::conversations::create_chat_channel,
        crate::chat_routes::conversations::update_chat_channel,
        crate::chat_routes::conversations::archive_chat_channel,
        crate::chat_routes::conversations::join_chat_channel,
        crate::chat_routes::conversations::leave_chat_channel,
        crate::chat_routes::conversations::add_chat_members,
        crate::chat_routes::conversations::remove_chat_member,
        crate::chat_routes::conversations::open_chat_dm,
        crate::chat_routes::conversations::list_chat_categories,
        crate::chat_routes::conversations::create_chat_category,
        crate::chat_routes::conversations::rename_chat_category,
        crate::chat_routes::conversations::delete_chat_category,
        crate::chat_routes::conversations::move_chat_item,
        crate::chat_routes::conversations::place_chat_channel,
        crate::chat_routes::messages::list_chat_messages,
        crate::chat_routes::messages::send_chat_message,
        crate::chat_routes::messages::forward_chat_message,
        crate::chat_routes::messages::edit_chat_message,
        crate::chat_routes::messages::delete_chat_message,
        crate::chat_routes::safety::report_chat_message,
        crate::chat_routes::safety::list_chat_reports,
        crate::chat_routes::safety::delete_reported_chat_message,
        crate::chat_routes::safety::list_chat_blocks,
        crate::chat_routes::safety::block_chat_user,
        crate::chat_routes::safety::unblock_chat_user,
        crate::chat_routes::messages::add_chat_reaction,
        crate::chat_routes::messages::remove_chat_reaction,
        crate::chat_routes::messages::pin_chat_message,
        crate::chat_routes::messages::list_chat_pins,
        crate::chat_routes::messages::list_chat_threads,
        crate::chat_routes::messages::list_followed_chat_threads,
        crate::chat_routes::messages::list_unread_chat_threads,
        crate::chat_routes::messages::get_chat_thread,
        crate::chat_routes::state::list_chat_states,
        crate::chat_routes::state::update_chat_state,
        crate::chat_routes::state::read_chat_conversation,
        crate::chat_routes::state::mark_chat_message_unread,
        crate::chat_routes::state::read_chat_thread,
        crate::chat_routes::state::follow_chat_thread,
        crate::chat_routes::state::read_all_chat,
        crate::chat_routes::state::restore_chat_read,
        crate::chat_routes::files::upload_chat_file,
        crate::chat_routes::files::download_chat_file,
        crate::chat_routes::files::list_chat_files,
        crate::chat_routes::messages::list_chat_search,
        crate::chat_routes::links::get_chat_link_preview,
        crate::chat_routes::links::get_content_image,
        crate::chat_routes::emoji::list_chat_emoji,
        crate::chat_routes::emoji::create_chat_emoji,
        crate::chat_routes::emoji::delete_chat_emoji,
        crate::chat_routes::emoji::get_chat_emoji_image,
        crate::chat_routes::stickers::list_chat_stickers,
        crate::chat_routes::stickers::create_chat_sticker,
        crate::chat_routes::stickers::delete_chat_sticker,
        crate::chat_routes::stickers::get_chat_sticker_image,
        crate::mail_routes::domains::list_mail_domains,
        crate::mail_routes::domains::create_mail_domain,
        crate::mail_routes::domains::get_mail_domain,
        crate::mail_routes::domains::delete_mail_domain,
        crate::mail_routes::domains::check_mail_domain,
        crate::mail_routes::domains::rotate_mail_domain_dkim,
        crate::mail_routes::domains::set_mail_domain_catch_all,
        crate::mail_routes::domains::set_mail_domain_route,
        crate::mail_routes::domains::set_mail_domain_send_route,
        crate::mail_routes::send_routes::list_instance_mail_send_routes,
        crate::mail_routes::send_routes::create_instance_mail_send_route,
        crate::mail_routes::send_routes::update_instance_mail_send_route,
        crate::mail_routes::send_routes::delete_instance_mail_send_route,
        crate::mail_routes::send_routes::test_instance_mail_send_route,
        crate::mail_routes::send_routes::set_mail_send_default,
        crate::mail_routes::send_routes::create_instance_mail_provider_send_route,
        crate::mail_routes::send_routes::list_workspace_mail_send_routes,
        crate::mail_routes::send_routes::create_workspace_mail_send_route,
        crate::mail_routes::send_routes::update_workspace_mail_send_route,
        crate::mail_routes::send_routes::delete_workspace_mail_send_route,
        crate::mail_routes::send_routes::test_workspace_mail_send_route,
        crate::mail_routes::send_routes::create_workspace_mail_provider_send_route,
        crate::mail_routes::providers::list_instance_mail_providers,
        crate::mail_routes::providers::create_instance_mail_provider,
        crate::mail_routes::providers::update_instance_mail_provider,
        crate::mail_routes::providers::delete_instance_mail_provider,
        crate::mail_routes::providers::list_workspace_mail_providers,
        crate::mail_routes::providers::create_workspace_mail_provider,
        crate::mail_routes::providers::update_workspace_mail_provider,
        crate::mail_routes::providers::delete_workspace_mail_provider,
        crate::mail_routes::domains::set_mail_domain_enabled,
        crate::mail_routes::domains::move_mail_domain,
        crate::mail_routes::mailboxes::list_mailboxes,
        crate::mail_routes::mailboxes::create_mailbox,
        crate::mail_routes::mailboxes::get_mailbox,
        crate::mail_routes::mailboxes::update_mailbox,
        crate::mail_routes::mailboxes::delete_mailbox,
        crate::mail_routes::mailboxes::set_mailbox_status,
        crate::mail_routes::mailboxes::add_mailbox_member,
        crate::mail_routes::mailboxes::remove_mailbox_member,
        crate::mail_routes::mailboxes::add_mailbox_alias,
        crate::mail_routes::mailboxes::update_mailbox_address,
        crate::mail_routes::mailboxes::remove_mailbox_address,
        crate::mail_routes::mailboxes::preview_personal_mailboxes,
        crate::mail_routes::mailboxes::create_personal_mailboxes,
        crate::mail_routes::compose::list_from_addresses,
        crate::mail_routes::compose::search_mail_contacts,
        crate::mail_routes::compose::delete_mail_contact,
        crate::mail_routes::mailboxes::get_mailbox_vacation,
        crate::mail_routes::mailboxes::put_mailbox_vacation,
        crate::mail_routes::compose::get_mail_signature,
        crate::mail_routes::compose::put_mail_signature,
        crate::mail_routes::compose::delete_mail_signature,
        crate::mail_routes::compose::list_mail_snippets,
        crate::mail_routes::compose::create_mail_snippet,
        crate::mail_routes::compose::update_mail_snippet,
        crate::mail_routes::compose::delete_mail_snippet,
        crate::mail_routes::compose::get_mail_settings,
        crate::mail_routes::compose::put_mail_settings,
        crate::mail_routes::drafts::list_mail_drafts,
        crate::mail_routes::drafts::create_mail_draft,
        crate::mail_routes::drafts::get_mail_draft,
        crate::mail_routes::drafts::update_mail_draft,
        crate::mail_routes::drafts::delete_mail_draft,
        crate::mail_routes::drafts::upload_mail_draft_file,
        crate::mail_routes::drafts::get_mail_draft_file,
        crate::mail_routes::drafts::check_mail_draft,
        crate::mail_routes::drafts::update_mail_draft_file,
        crate::mail_routes::drafts::delete_mail_draft_file,
        crate::mail_routes::send::send_mail_draft,
        crate::mail_routes::send::cancel_mail_outbound,
        crate::mail_routes::content::revoke_mail_file_link,
        crate::mail_routes::content::download_mail_file,
        crate::mail_routes::send::list_mail_outbound,
        crate::mail_routes::admin::list_mail_send_policies,
        crate::mail_routes::admin::get_mail_send_policy_admin,
        crate::mail_routes::admin::set_mail_send_policy,
        crate::mail_routes::admin::get_mail_send_tiers,
        crate::mail_routes::admin::set_mail_send_tiers,
        crate::mail_routes::admin::resume_mail_sending,
        crate::mail_routes::admin::get_mail_send_policy,
        crate::mail_routes::suppressions::retry_mail_recipient,
        crate::mail_routes::suppressions::list_mail_suppressions,
        crate::mail_routes::suppressions::add_mail_suppression,
        crate::mail_routes::suppressions::delete_mail_suppression,
        crate::mail_routes::labels::list_mail_labels,
        crate::mail_routes::labels::create_mail_label,
        crate::mail_routes::labels::update_mail_label,
        crate::mail_routes::labels::delete_mail_label,
        crate::mail_routes::threads::list_mail_threads,
        crate::mail_routes::threads::get_mail_thread,
        crate::mail_routes::threads::update_mail_thread,
        crate::mail_routes::threads::update_mail_threads,
        crate::mail_routes::threads::get_mail_counts,
        crate::mail_routes::threads::search_mail,
        crate::mail_routes::threads::get_mail_me,
        crate::mail_routes::content::create_mail_view_url,
        crate::mail_routes::content::get_mail_content,
        crate::mail_routes::content::get_mail_part,
        crate::mail_routes::inbound::post_inbound,
        crate::mail_routes::events::post_mail_events,
        crate::mail_routes::content::get_mail_image,
        crate::mail_routes::content::download_mail_attachment,
        crate::mail_routes::content::download_mail_message,
        crate::mail_routes::content::set_mail_sender_pref,
        crate::mail_routes::admin::get_mail_admin,
        crate::mail_routes::admin::set_mail_admin,
        crate::mail_routes::certificate::get_mail_certificate,
        crate::mail_routes::certificate::start_mail_certificate,
        crate::mail_routes::certificate::verify_mail_certificate,
        crate::mail_routes::certificate::cancel_mail_certificate_order,
        crate::mail_routes::admin::create_mail_test_address,
        crate::mail_routes::admin::get_mail_test_address,
        crate::mail_routes::admin::list_failed_mail_receipts,
        crate::mail_routes::admin::retry_mail_receipt,
        crate::chat_routes::hooks::list_chat_webhooks,
        crate::chat_routes::hooks::create_chat_webhook,
        crate::chat_routes::hooks::update_chat_webhook,
        crate::chat_routes::hooks::rotate_chat_webhook,
        crate::chat_routes::hooks::delete_chat_webhook,
        crate::chat_routes::hooks::post_incoming_webhook,
        crate::chat_routes::hooks::post_action_response,
        crate::chat_routes::events::read_hook_messages,
        crate::chat_routes::interactions::click_chat_action,
        crate::chat_routes::interactions::set_chat_webhook_interactivity,
        crate::chat_routes::interactions::get_chat_webhook_signing_secret,
        crate::chat_routes::interactions::rotate_chat_webhook_signing_secret,
        crate::chat_routes::interactions::list_chat_webhook_deliveries,
        crate::webhooks::routes::list_webhooks,
        crate::webhooks::routes::create_webhook,
        crate::webhooks::routes::get_webhook,
        crate::webhooks::routes::update_webhook,
        crate::webhooks::routes::delete_webhook,
        crate::webhooks::routes::rotate_webhook_secret,
        crate::webhooks::routes::list_webhook_deliveries,
        crate::webhooks::routes::retry_webhook_delivery,
        crate::drive::routes::api_docs::list_drives,
        crate::drive::routes::api_docs::get_personal_drive,
        crate::drive::routes::api_docs::create_drive,
        crate::drive::routes::api_docs::update_drive,
        crate::drive::routes::api_docs::admin_update_drive,
        crate::drive::routes::api_docs::trash_drive,
        crate::drive::routes::api_docs::list_drive_members,
        crate::drive::routes::api_docs::set_drive_member,
        crate::drive::routes::api_docs::admin_set_drive_member,
        crate::drive::routes::api_docs::remove_drive_member,
        crate::drive::routes::api_docs::admin_remove_drive_member,
        crate::drive::routes::api_docs::list_drive_items,
        crate::drive::routes::api_docs::get_drive_item,
        crate::drive::routes::api_docs::create_drive_folder,
        crate::drive::routes::api_docs::save_to_drive,
        crate::drive::routes::api_docs::rename_drive_item,
        crate::drive::routes::api_docs::move_drive_items,
        crate::drive::routes::api_docs::copy_drive_item,
        crate::drive::routes::api_docs::star_drive_item,
        crate::drive::routes::api_docs::unstar_drive_item,
        crate::drive::routes::api_docs::view_drive_item,
        crate::drive::routes::api_docs::trash_drive_items,
        crate::drive::routes::api_docs::restore_drive_item,
        crate::drive::routes::api_docs::delete_drive_item,
        crate::drive::routes::api_docs::list_drive_trash,
        crate::drive::routes::api_docs::empty_drive_trash,
        crate::drive::routes::api_docs::search_drive,
        crate::drive::routes::api_docs::list_drive_recent,
        crate::drive::routes::api_docs::list_drive_starred,
        crate::drive::routes::api_docs::get_drive_item_access,
        crate::drive::routes::api_docs::set_drive_share,
        crate::drive::routes::api_docs::remove_drive_share,
        crate::drive::routes::api_docs::list_drive_shared_with_me,
        crate::drive::routes::api_docs::list_drive_admin_drives,
        crate::drive::routes::api_docs::list_drive_orphans,
        crate::drive::routes::api_docs::transfer_drive_orphan,
        crate::drive::routes::api_docs::delete_drive_orphan,
        crate::drive::routes::api_docs::download_drive_item,
        crate::drive::routes::api_docs::download_drive_zip,
        crate::drive::routes::api_docs::drive_upload_options,
        crate::drive::routes::api_docs::create_drive_upload,
        crate::drive::routes::api_docs::get_drive_upload,
        crate::drive::routes::api_docs::append_drive_upload,
        crate::drive::routes::api_docs::delete_drive_upload,
        crate::drive::routes::api_docs::public_list_drives,
        crate::drive::routes::api_docs::public_get_personal_drive,
        crate::drive::routes::api_docs::public_list_drive_items,
        crate::drive::routes::api_docs::public_get_drive_item,
        crate::drive::routes::api_docs::public_create_drive_folder,
        crate::drive::routes::api_docs::public_rename_drive_item,
        crate::drive::routes::api_docs::public_move_drive_items,
        crate::drive::routes::api_docs::public_copy_drive_item,
        crate::drive::routes::api_docs::public_trash_drive_items,
        crate::drive::routes::api_docs::public_restore_drive_item,
        crate::drive::routes::api_docs::public_list_drive_trash,
        crate::drive::routes::api_docs::public_search_drive,
        crate::drive::routes::api_docs::public_list_drive_recent,
        crate::drive::routes::api_docs::public_list_drive_starred,
        crate::drive::routes::api_docs::public_download_drive_item,
        crate::drive::routes::api_docs::public_download_drive_zip,
        crate::drive::routes::api_docs::public_drive_upload_options,
        crate::drive::routes::api_docs::public_create_drive_upload,
        crate::drive::routes::api_docs::public_get_drive_upload,
        crate::drive::routes::api_docs::public_append_drive_upload,
        crate::drive::routes::api_docs::public_delete_drive_upload,
    )
)]
struct ApiDocument;

struct ProblemDetails;

impl Modify for ProblemDetails {
    fn modify(&self, openapi: &mut OpenApiDocument) {
        // The role table, published so generated test fixtures cannot drift from `Policy`.
        let role_permissions: serde_json::Map<String, serde_json::Value> = [
            WorkspaceRole::Owner,
            WorkspaceRole::Admin,
            WorkspaceRole::Member,
            WorkspaceRole::Guest,
        ]
        .into_iter()
        .map(|role| {
            (
                role.as_str().to_owned(),
                serde_json::json!(Policy::permissions(role)),
            )
        })
        .collect();
        openapi.extensions = Some(
            ExtensionsBuilder::new()
                .add("x-role-permissions", role_permissions)
                .build(),
        );
        openapi
            .components
            .as_mut()
            .expect("OpenAPI components exist")
            .add_security_scheme(
                "cookieAuth",
                SecurityScheme::ApiKey(ApiKey::Cookie(ApiKeyValue::new("__Host-orbit_session"))),
            );
        openapi
            .components
            .as_mut()
            .expect("OpenAPI components exist")
            .add_security_scheme(
                "bearerAuth",
                SecurityScheme::Http(utoipa::openapi::security::Http::new(
                    utoipa::openapi::security::HttpAuthScheme::Bearer,
                )),
            );

        for (route, path) in &mut openapi.paths.paths {
            for operation in [
                &mut path.get,
                &mut path.put,
                &mut path.post,
                &mut path.delete,
                &mut path.options,
                &mut path.head,
                &mut path.patch,
                &mut path.trace,
            ]
            .into_iter()
            .flatten()
            {
                let operation_id = operation.operation_id.clone().unwrap_or_default();
                let public_api = public_api_operation(route, &operation_id);
                let schema = if public_api {
                    "Problem"
                } else {
                    problem_schema(route)
                };
                operation.security =
                    Some(if operation_id == "create_discord_event" || public_api {
                        vec![SecurityRequirement::new("bearerAuth", Vec::<String>::new())]
                    } else if public_operation(&operation_id) {
                        vec![SecurityRequirement::default()]
                    } else if matches!(
                        operation_id.as_str(),
                        "accept_invitation"
                            | "start_provider_sign_in"
                            | "exchange_provider_sign_in"
                    ) {
                        vec![
                            SecurityRequirement::default(),
                            SecurityRequirement::new("cookieAuth", Vec::<String>::new()),
                        ]
                    } else {
                        vec![SecurityRequirement::new("cookieAuth", Vec::<String>::new())]
                    });
                operation.parameters.get_or_insert_default().push(
                    ParameterBuilder::new()
                        .name("X-Orbit-Contract")
                        .parameter_in(ParameterIn::Header)
                        .required(Required::False)
                        .description(Some(format!(
                            "Frontend contract identifier. Unsupported values return contract_mismatch; current value: {CONTRACT_ID}."
                        )))
                        .schema(Some(
                            ObjectBuilder::new().schema_type(Type::String),
                        ))
                        .build(),
                );

                let responses = if public_api {
                    public_api_responses(&operation_id)
                } else {
                    problem_responses(&operation_id)
                };
                for (status, description) in responses {
                    operation
                        .responses
                        .responses
                        .insert(status.to_owned(), problem_response(&description, schema));
                }
                add_download_media_types(&operation_id, operation);
                operation.responses.responses.insert(
                    "default".to_owned(),
                    problem_response("internal_error or another documented stable code", schema),
                );
            }
        }
    }
}

fn problem_schema(route: &str) -> &'static str {
    if route.contains("/drive/") {
        "DriveProblem"
    } else if route.contains("/integrations/discord") || route.contains("/mail/") {
        "TaskProblem"
    } else if route.contains("/attachments") {
        "AttachmentProblem"
    } else if route.contains("/tasks")
        || route.contains("/projects")
        || route.contains("/labels")
        || route.contains("/views")
        || route.contains("/view-")
        || route.contains("/pages")
        || route.contains("/databases")
        || route.contains("/teamspaces")
        || route.contains("/imports/")
        || route.contains("/chat/")
        || route.contains("/mail/")
        || route.contains("/billing")
        || route.contains("/webhooks")
    {
        "TaskProblem"
    } else if route.starts_with("/api/v1/auth") || route.starts_with("/api/v1/setup") {
        "AuthProblem"
    } else {
        "WorkspaceProblem"
    }
}

fn public_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "setup_status"
            | "setup_complete"
            | "login"
            | "recovery_request"
            | "recovery_complete"
            | "auth_options"
            | "registration_request"
            | "registration_complete"
            | "preview_invitation"
            | "github_webhook"
            | "post_incoming_webhook"
            | "post_action_response"
            | "read_hook_messages"
            | "github_manifest_callback"
            | "github_connection_callback"
            | "get_mail_content"
            | "get_mail_part"
            | "get_mail_image"
            | "post_inbound"
            | "post_mail_events"
            | "stripe_webhook"
            | "provider_callback"
            | "link_provider_sign_in"
    )
}

/// The public REST API (`crate::public_api`) under `/api/public/v1`, apart from the Discord
/// endpoint, which has its own errors.
fn public_api_operation(route: &str, operation_id: &str) -> bool {
    route.starts_with("/api/public/v1/") && operation_id != "create_discord_event"
}

/// The problem codes of the public REST API, as `crate::public_api` writes them.
fn public_api_responses(operation_id: &str) -> BTreeMap<&'static str, String> {
    let mut responses = BTreeMap::<&str, Vec<&str>>::new();
    // From the HTTP layer in front of every route.
    add_code(&mut responses, "400", "invalid_proxy_headers");
    add_code(&mut responses, "409", "contract_mismatch");
    add_code(&mut responses, "413", "request_too_large");
    add_code(&mut responses, "429", "rate_limit_exceeded");
    add_code(&mut responses, "500", "internal_error");
    add_code(&mut responses, "401", "unauthorized");
    // `GET /me` needs no scope.
    if operation_id != "public_get_me" {
        add_code(&mut responses, "403", "insufficient_scope");
    }
    add_code(&mut responses, "404", "not_found");
    if matches!(
        operation_id,
        "public_list_statuses"
            | "public_list_labels"
            | "public_list_members"
            | "public_list_tasks"
            | "public_get_task"
            | "public_list_comments"
            | "public_list_doc_versions"
            | "public_query_database"
            | "public_create_export"
            | "public_list_task_trash"
            | "public_list_task_activity"
            | "public_list_messages"
            | "public_get_thread"
            | "public_search_messages"
    ) {
        add_code(&mut responses, "400", "invalid_request");
    }
    if matches!(
        operation_id,
        "public_create_export" | "public_get_export" | "public_download_export"
    ) {
        // The token's creator is no longer an owner or admin (a full export).
        add_code(&mut responses, "403", "workspace_action_forbidden");
    }
    match operation_id {
        "public_create_export" => add_code(&mut responses, "403", "origin_forbidden"),
        "public_download_export" => add_code(&mut responses, "409", "export_not_ready"),
        _ => {}
    }
    if matches!(
        operation_id,
        "public_list_statuses"
            | "public_list_labels"
            | "public_list_tasks"
            | "public_list_comments"
            | "public_list_doc_versions"
            | "public_list_task_trash"
            | "public_list_task_activity"
    ) {
        add_code(&mut responses, "400", "invalid_cursor");
    }
    let write = matches!(
        operation_id,
        "public_create_task"
            | "public_update_task"
            | "public_delete_task"
            | "public_create_comment"
            | "public_create_doc"
            | "public_update_doc"
            | "public_move_doc"
            | "public_delete_doc"
            | "public_create_database_row"
            | "public_update_database_row"
            | "public_trash_database_rows"
            | "public_create_database"
            | "public_create_database_view"
            | "public_update_database_view"
            | "public_delete_database_view"
            | "public_create_database_link"
            | "public_delete_database_link"
            | "public_update_comment"
            | "public_delete_comment"
            | "public_create_doc_comment"
            | "public_restore_task"
            | "public_restore_doc"
            | "public_create_milestone"
            | "public_update_milestone"
            | "public_delete_milestone"
            | "public_create_cycle"
            | "public_update_cycle"
            | "public_delete_cycle"
            | "public_delete_status"
            | "public_delete_label"
            | "public_log_time"
            | "public_update_time_entry"
            | "public_delete_time_entry"
    );
    if write {
        add_code(&mut responses, "400", "invalid_request");
        add_code(&mut responses, "402", "workspace_read_only");
        add_code(&mut responses, "403", "origin_forbidden");
        add_code(&mut responses, "503", "service_unavailable");
    }
    if matches!(
        operation_id,
        "public_create_task"
            | "public_create_doc"
            | "public_create_database_row"
            | "public_create_database"
    ) {
        add_code(&mut responses, "402", "trial_limit_reached");
    }
    if matches!(
        operation_id,
        "public_create_doc" | "public_update_doc" | "public_create_database_row"
    ) {
        add_code(&mut responses, "413", "doc_too_large");
    }
    if matches!(
        operation_id,
        "public_create_task"
            | "public_update_task"
            | "public_create_comment"
            | "public_create_doc"
            | "public_update_doc"
            | "public_move_doc"
            | "public_query_database"
            | "public_create_database_row"
            | "public_update_database_row"
            | "public_trash_database_rows"
            | "public_create_database"
            | "public_create_database_view"
            | "public_update_database_view"
            | "public_create_database_link"
            | "public_log_time"
            | "public_update_time_entry"
    ) {
        add_code(&mut responses, "422", "validation_failed");
    }
    if matches!(
        operation_id,
        "public_update_task"
            | "public_delete_task"
            | "public_update_doc"
            | "public_move_doc"
            | "public_delete_doc"
            | "public_update_comment"
            | "public_delete_comment"
            | "public_restore_task"
            | "public_restore_doc"
            | "public_update_milestone"
            | "public_delete_milestone"
            | "public_update_cycle"
            | "public_delete_cycle"
            | "public_delete_status"
            | "public_delete_label"
            | "public_update_time_entry"
    ) {
        add_code(&mut responses, "409", "conflict");
    }
    if matches!(
        operation_id,
        "public_create_task"
            | "public_update_task"
            | "public_delete_task"
            | "public_create_comment"
            | "public_restore_task"
            | "public_update_time_entry"
    ) {
        add_code(&mut responses, "409", "task_conflict");
    }
    match operation_id {
        "public_create_task" => {
            add_code(&mut responses, "422", "parent_cycle");
            add_code(&mut responses, "422", "parent_invalid");
        }
        "public_update_task" => {
            add_code(&mut responses, "409", "github_content_read_only");
            add_code(&mut responses, "409", "github_linked_move");
            add_code(&mut responses, "503", "task_busy");
        }
        // `permanent=true` without a workspace owner or admin.
        "public_delete_task" => add_code(&mut responses, "403", "workspace_action_forbidden"),
        "public_update_doc" => {
            add_code(&mut responses, "423", "page_locked");
            add_code(&mut responses, "503", "page_busy");
        }
        "public_create_database" => add_code(&mut responses, "409", "database_in_database"),
        "public_move_doc" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "409", "database_in_database");
            add_code(&mut responses, "409", "database_row_limit");
        }
        "public_create_database_row" => {
            add_code(&mut responses, "409", "database_row_limit");
            add_code(&mut responses, "409", "conflict");
            add_code(&mut responses, "503", "page_busy");
        }
        "public_update_database_row" => {
            add_code(&mut responses, "409", "conflict");
            add_code(&mut responses, "423", "page_locked");
            add_code(&mut responses, "503", "page_busy");
        }
        "public_create_database_view" => {
            add_code(&mut responses, "409", "database_view_limit");
            add_code(&mut responses, "409", "database_link_view_limit");
            add_code(&mut responses, "423", "page_locked");
        }
        "public_update_database_view" => add_code(&mut responses, "423", "page_locked"),
        "public_delete_database_view" => {
            add_code(&mut responses, "409", "database_last_view");
            add_code(&mut responses, "423", "page_locked");
        }
        // The host doc changed after it was read, or is locked or too large for one more block.
        "public_create_database_link" | "public_delete_database_link" => {
            add_code(&mut responses, "409", "conflict");
            add_code(&mut responses, "413", "doc_too_large");
            add_code(&mut responses, "423", "page_locked");
            add_code(&mut responses, "503", "page_busy");
        }
        _ => {}
    }
    setup_responses(operation_id, &mut responses);
    project_responses(operation_id, &mut responses);
    doc_action_responses(operation_id, &mut responses);
    database_action_responses(operation_id, &mut responses);
    inbox_view_file_responses(operation_id, &mut responses);
    drive_errors(operation_id, true, &mut responses);
    responses
        .into_iter()
        .map(|(status, codes)| (status, codes.join(", ")))
        .collect()
}

type Codes = BTreeMap<&'static str, Vec<&'static str>>;

/// Notifications, saved views and files (`public_api::{notifications, views, files}`).
fn inbox_view_file_responses(operation_id: &str, responses: &mut Codes) {
    let personal = matches!(
        operation_id,
        "public_list_notifications"
            | "public_read_notification"
            | "public_read_all_notifications"
            | "public_list_views"
            | "public_create_view"
            | "public_get_view"
            | "public_update_view"
            | "public_delete_view"
            | "public_favorite_view"
            | "public_unfavorite_view"
            | "public_reorder_view_favorites"
            | "public_upload_task_attachment"
            | "public_delete_task_attachment"
            | "public_upload_comment_attachment"
            | "public_delete_comment_attachment"
    );
    if personal {
        // A service-account token, or (views and comment files) the member's role.
        add_code(responses, "403", "workspace_action_forbidden");
    }
    let write = matches!(
        operation_id,
        "public_read_notification"
            | "public_read_all_notifications"
            | "public_create_view"
            | "public_update_view"
            | "public_delete_view"
            | "public_favorite_view"
            | "public_unfavorite_view"
            | "public_reorder_view_favorites"
            | "public_upload_task_attachment"
            | "public_delete_task_attachment"
            | "public_upload_comment_attachment"
            | "public_delete_comment_attachment"
            | "public_upload_doc_file"
    );
    if write {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "402", "workspace_read_only");
        add_code(responses, "403", "origin_forbidden");
        add_code(responses, "503", "service_unavailable");
    }
    if matches!(
        operation_id,
        "public_list_notifications"
            | "public_list_task_attachments"
            | "public_list_comment_attachments"
    ) {
        add_code(responses, "400", "invalid_request");
    }
    if matches!(operation_id, "public_create_view" | "public_update_view") {
        add_code(responses, "422", "validation_failed");
    }
    if operation_id == "public_update_view" {
        add_code(responses, "409", "conflict");
    }
    if matches!(
        operation_id,
        "public_upload_task_attachment"
            | "public_upload_comment_attachment"
            | "public_upload_doc_file"
    ) {
        add_code(responses, "413", "upload_too_large");
        add_code(responses, "413", "storage_quota_exceeded");
    }
}

/// Project setup (`public_api::setup`) and task relations (`public_api::relations`).
fn setup_responses(operation_id: &str, responses: &mut Codes) {
    let write = matches!(
        operation_id,
        "public_create_project"
            | "public_update_project"
            | "public_create_status"
            | "public_update_status"
            | "public_create_label"
            | "public_update_label"
            | "public_create_relation"
            | "public_delete_relation"
    );
    if write {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "402", "workspace_read_only");
        add_code(responses, "403", "origin_forbidden");
        add_code(responses, "503", "service_unavailable");
    }
    // A taken project key or label name, or a stale `expected_version`.
    if matches!(
        operation_id,
        "public_create_project"
            | "public_update_project"
            | "public_update_status"
            | "public_create_label"
            | "public_update_label"
    ) {
        add_code(responses, "409", "conflict");
    }
    // A field the repository refuses (a status category, the Duplicate status, a task that is
    // not a live task of an approved project).
    if matches!(
        operation_id,
        "public_update_project"
            | "public_create_status"
            | "public_update_status"
            | "public_create_label"
            | "public_update_label"
            | "public_create_relation"
    ) {
        add_code(responses, "422", "validation_failed");
    }
    match operation_id {
        "public_create_project" => add_code(responses, "403", "all_projects_required"),
        // A duplicate relation, or `blocks` the other way round.
        "public_create_relation" => add_code(responses, "409", "task_conflict"),
        _ => {}
    }
}

/// Project lifecycle, members, reorders and task bulk writes (`public_api::projects`).
fn project_responses(operation_id: &str, responses: &mut Codes) {
    let write = matches!(
        operation_id,
        "public_bulk_update_tasks"
            | "public_reorder_tasks"
            | "public_empty_task_trash"
            | "public_delete_project"
            | "public_restore_project"
            | "public_purge_project"
            | "public_add_project_member"
            | "public_remove_project_member"
            | "public_reorder_statuses"
            | "public_reorder_milestones"
            | "public_move_unfinished_cycle_tasks"
    );
    if write {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "402", "workspace_read_only");
        add_code(responses, "403", "origin_forbidden");
        add_code(responses, "503", "service_unavailable");
    }
    if matches!(operation_id, "public_list_project_trash") {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "400", "invalid_cursor");
    }
    // A token for chosen projects (trash), or a creator without the role or permission.
    if matches!(
        operation_id,
        "public_empty_task_trash"
            | "public_list_project_trash"
            | "public_get_trashed_project"
            | "public_delete_project"
            | "public_restore_project"
            | "public_purge_project"
            | "public_add_project_member"
            | "public_remove_project_member"
            | "public_reorder_statuses"
    ) {
        add_code(responses, "403", "workspace_action_forbidden");
    }
    match operation_id {
        "public_bulk_update_tasks" | "public_reorder_tasks" => {
            add_code(responses, "409", "conflict");
            add_code(responses, "409", "task_conflict");
            add_code(responses, "422", "validation_failed");
            add_code(responses, "422", "parent_cycle");
            add_code(responses, "422", "parent_invalid");
            add_code(responses, "503", "task_busy");
        }
        "public_reorder_statuses" | "public_reorder_milestones" | "public_delete_project" => {
            add_code(responses, "409", "conflict");
        }
        // A stale version, or a live project that took the key.
        "public_restore_project" => {
            add_code(responses, "409", "conflict");
            add_code(responses, "409", "task_conflict");
        }
        "public_purge_project" => add_code(responses, "409", "conflict"),
        "public_add_project_member" => add_code(responses, "409", "task_conflict"),
        "public_move_unfinished_cycle_tasks" => add_code(responses, "409", "conflict"),
        _ => {}
    }
}

/// Doc actions, teamspaces and doc comment threads (`public_api::doc_actions`).
fn doc_action_responses(operation_id: &str, responses: &mut Codes) {
    if matches!(
        operation_id,
        "public_search_docs" | "public_list_recent_docs"
    ) {
        add_code(responses, "400", "invalid_request");
    }
    let write = matches!(
        operation_id,
        "public_add_favorite_doc"
            | "public_remove_favorite_doc"
            | "public_move_favorite_doc"
            | "public_duplicate_doc"
            | "public_lock_doc"
            | "public_restore_doc_version"
            | "public_purge_doc"
            | "public_empty_doc_trash"
            | "public_create_teamspace"
            | "public_update_teamspace"
            | "public_delete_teamspace"
            | "public_move_teamspace"
            | "public_update_doc_comment"
            | "public_delete_doc_comment"
            | "public_resolve_doc_thread"
            | "public_reopen_doc_thread"
            | "public_delete_doc_thread"
    );
    if !write {
        return;
    }
    add_code(responses, "400", "invalid_request");
    add_code(responses, "402", "workspace_read_only");
    add_code(responses, "403", "origin_forbidden");
    add_code(responses, "503", "service_unavailable");
    match operation_id {
        "public_duplicate_doc" => {
            add_code(responses, "402", "trial_limit_reached");
            add_code(responses, "409", "database_row_limit");
        }
        "public_restore_doc_version" => {
            add_code(responses, "409", "conflict");
            add_code(responses, "423", "page_locked");
            add_code(responses, "503", "page_busy");
        }
        "public_lock_doc" => add_code(responses, "503", "page_busy"),
        // Not in the trash or a stale version (409); a teamspace doc without owner or admin.
        "public_purge_doc" | "public_empty_doc_trash" => {
            add_code(responses, "409", "conflict");
            add_code(responses, "403", "workspace_action_forbidden");
        }
        "public_update_teamspace" | "public_move_teamspace" => {
            add_code(responses, "409", "conflict");
        }
        "public_delete_teamspace"
        | "public_update_doc_comment"
        | "public_delete_doc_comment"
        | "public_delete_doc_thread" => {
            add_code(responses, "409", "conflict");
            add_code(responses, "403", "workspace_action_forbidden");
        }
        _ => {}
    }
}

/// Database row moves, templates and formula previews (`public_api::database_actions`).
fn database_action_responses(operation_id: &str, responses: &mut Codes) {
    let write = matches!(
        operation_id,
        "public_move_database_row"
            | "public_create_database_template"
            | "public_update_database_template"
            | "public_delete_database_template"
    );
    if write {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "402", "workspace_read_only");
        add_code(responses, "403", "origin_forbidden");
        add_code(responses, "503", "service_unavailable");
        add_code(responses, "423", "page_locked");
    }
    match operation_id {
        // A value that does not fit its property.
        "public_move_database_row" => add_code(responses, "422", "validation_failed"),
        "public_create_database_template" => add_code(responses, "402", "trial_limit_reached"),
        // An expression that is too long, or a time zone that is not one.
        "public_preview_database_formula" => add_code(responses, "400", "invalid_request"),
        _ => {}
    }
}

fn problem_responses(operation_id: &str) -> BTreeMap<&'static str, String> {
    let mut responses = BTreeMap::<&str, Vec<&str>>::new();
    add_code(&mut responses, "400", "invalid_proxy_headers");
    add_code(&mut responses, "409", "contract_mismatch");
    add_code(&mut responses, "413", "request_too_large");
    add_code(&mut responses, "500", "internal_error");
    if unsafe_operation(operation_id)
        && !matches!(
            operation_id,
            "create_discord_event"
                | "github_webhook"
                | "stripe_webhook"
                | "post_incoming_webhook"
                | "post_action_response"
        )
    {
        add_code(&mut responses, "403", "origin_forbidden");
    }
    if !public_operation(operation_id) && operation_id != "create_discord_event" {
        add_code(&mut responses, "401", "authentication_required");
    }
    if invalid_request_operation(operation_id) {
        add_code(&mut responses, "400", "invalid_request");
    }

    match operation_id {
        "setup_complete" => {
            add_code(&mut responses, "401", "invalid_setup_token");
            add_code(&mut responses, "409", "setup_unavailable");
            add_code(&mut responses, "422", "invalid_password");
        }
        "login" => {
            add_code(&mut responses, "401", "invalid_credentials");
            add_code(&mut responses, "429", "authentication_throttled");
        }
        "recovery_complete" => {
            add_code(&mut responses, "400", "invalid_recovery_token");
            add_code(&mut responses, "422", "invalid_password");
        }
        "registration_request" => {
            add_code(&mut responses, "403", "registration_closed");
            add_code(&mut responses, "422", "invalid_email");
        }
        "registration_complete" => {
            add_code(&mut responses, "400", "invalid_registration_token");
            add_code(&mut responses, "403", "registration_closed");
            add_code(&mut responses, "409", "account_exists");
            add_code(&mut responses, "422", "invalid_display_name");
            add_code(&mut responses, "422", "invalid_password");
        }
        "update_me" => {
            add_code(&mut responses, "422", "invalid_display_name");
            add_code(&mut responses, "422", "invalid_profile");
        }
        "put_status" => add_code(&mut responses, "422", "invalid_status"),
        "create_push_subscription" => add_code(&mut responses, "422", "invalid_subscription"),
        "create_apns_device" | "create_fcm_device" => {
            add_code(&mut responses, "422", "invalid_token");
            add_code(&mut responses, "503", "push_not_configured");
        }
        "put_shortcuts" => add_code(&mut responses, "422", "invalid_shortcuts"),
        "change_password" => {
            add_code(&mut responses, "401", "invalid_credentials");
            add_code(&mut responses, "401", "reauthentication_required");
            add_code(&mut responses, "422", "invalid_password");
        }
        "start_provider_sign_in" => {
            add_code(&mut responses, "401", "authentication_required");
            add_code(&mut responses, "404", "provider_not_configured");
            add_code(&mut responses, "422", "invalid_code_challenge");
            add_code(&mut responses, "422", "invalid_redirect");
            add_code(&mut responses, "422", "invalid_return_to");
            add_code(&mut responses, "503", "authentication_busy");
        }
        "exchange_provider_sign_in" => {
            add_code(&mut responses, "400", "invalid_handoff");
            add_code(&mut responses, "400", "provider_denied");
            add_code(&mut responses, "401", "authentication_required");
            add_code(&mut responses, "403", "registration_closed");
            add_code(&mut responses, "403", "account_email_unverified");
            add_code(&mut responses, "403", "link_needs_sign_in");
            add_code(&mut responses, "403", "account_suspended");
            add_code(&mut responses, "403", "session_mismatch");
            add_code(&mut responses, "403", "identity_mismatch");
            add_code(&mut responses, "409", "identity_in_use");
            add_code(&mut responses, "409", "identity_conflict");
            add_code(&mut responses, "409", "provider_already_connected");
            add_code(&mut responses, "422", "provider_email_unverified");
            add_code(&mut responses, "502", "provider_failed");
            add_code(&mut responses, "503", "authentication_busy");
        }
        "link_provider_sign_in" => {
            add_code(&mut responses, "400", "invalid_password_token");
            add_code(&mut responses, "401", "invalid_credentials");
            add_code(&mut responses, "403", "account_suspended");
            add_code(&mut responses, "409", "identity_conflict");
            add_code(&mut responses, "429", "authentication_throttled");
            add_code(&mut responses, "503", "authentication_busy");
        }
        "disconnect_connected_account" => {
            add_code(&mut responses, "404", "identity_not_found");
            add_code(&mut responses, "409", "last_sign_in_method");
        }
        "save_sign_in_provider" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "provider_not_found");
            add_code(&mut responses, "422", "invalid_sign_in_provider");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "remove_sign_in_provider" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "provider_not_found");
        }
        "revoke_session" => add_code(&mut responses, "404", "session_not_found"),
        "preview_invitation" => add_code(&mut responses, "404", "invitation_not_found"),
        "accept_invitation" => {
            add_code(&mut responses, "403", "invitation_email_mismatch");
            add_code(&mut responses, "404", "invitation_not_found");
            add_code(&mut responses, "409", "workspace_conflict");
            add_code(&mut responses, "422", "invalid_registration");
            add_code(&mut responses, "422", "invalid_password");
            add_code(&mut responses, "429", "invitation_registration_throttled");
        }
        "create_discord_event" => {
            add_code(&mut responses, "401", "api_token_required");
            add_code(&mut responses, "401", "invalid_api_token");
            add_code(&mut responses, "403", "api_token_scope_forbidden");
            add_code(&mut responses, "409", "integration_event_conflict");
            add_code(&mut responses, "422", "validation_failed");
            add_code(&mut responses, "422", "integration_project_unavailable");
        }
        "post_action_response" => {
            add_code(&mut responses, "400", "invalid_json");
            add_code(&mut responses, "402", "workspace_read_only");
            add_code(&mut responses, "403", "chat_channel_archived");
            add_code(&mut responses, "404", "response_url_not_found");
            add_code(&mut responses, "413", "payload_too_large");
            add_code(&mut responses, "415", "unsupported_media_type");
            add_code(&mut responses, "422", "validation_failed");
            add_code(&mut responses, "429", "rate_limit_exceeded");
        }
        "read_hook_messages" => {
            add_code(&mut responses, "404", "webhook_not_found");
            add_code(&mut responses, "422", "validation_failed");
            add_code(&mut responses, "429", "rate_limit_exceeded");
        }
        "post_incoming_webhook" => {
            add_code(&mut responses, "400", "invalid_json");
            add_code(&mut responses, "402", "workspace_read_only");
            add_code(&mut responses, "403", "chat_channel_archived");
            add_code(&mut responses, "404", "webhook_not_found");
            add_code(&mut responses, "413", "payload_too_large");
            add_code(&mut responses, "415", "unsupported_media_type");
            add_code(&mut responses, "422", "validation_failed");
            add_code(&mut responses, "429", "rate_limit_exceeded");
        }
        "github_webhook" => {
            add_code(&mut responses, "401", "invalid_github_signature");
            add_code(&mut responses, "503", "app_key_missing");
            add_code(&mut responses, "503", "app_key_invalid");
            add_code(&mut responses, "409", "github_labels_ambiguous");
        }
        "get_billing" => {
            add_code(&mut responses, "404", "billing_workspace_not_found");
        }
        "billing_checkout" => {
            add_code(&mut responses, "403", "billing_owner_required");
            add_code(&mut responses, "404", "billing_workspace_not_found");
            add_code(&mut responses, "409", "subscription_active");
            add_code(&mut responses, "422", "unknown_plan");
            add_code(&mut responses, "502", "stripe_unavailable");
        }
        "billing_portal" => {
            add_code(&mut responses, "403", "billing_owner_required");
            add_code(&mut responses, "404", "billing_workspace_not_found");
            add_code(&mut responses, "409", "billing_customer_missing");
            add_code(&mut responses, "502", "stripe_unavailable");
        }
        "stripe_webhook" => {
            add_code(&mut responses, "400", "invalid_stripe_signature");
            add_code(&mut responses, "400", "invalid_stripe_event");
        }
        "github_workspace_settings" => {
            add_code(&mut responses, "404", "github_workspace_not_found");
        }
        "list_webhooks"
        | "create_webhook"
        | "get_webhook"
        | "update_webhook"
        | "delete_webhook"
        | "rotate_webhook_secret"
        | "list_webhook_deliveries"
        | "retry_webhook_delivery" => {
            add_code(&mut responses, "403", "webhook_manager_required");
            add_code(&mut responses, "404", "webhook_not_found");
            if matches!(operation_id, "create_webhook" | "update_webhook") {
                add_code(&mut responses, "422", "validation_failed");
            }
            if matches!(operation_id, "create_webhook" | "rotate_webhook_secret") {
                add_code(&mut responses, "503", "app_key_missing");
            }
            if operation_id == "retry_webhook_delivery" {
                add_code(&mut responses, "409", "webhook_delivery_not_retryable");
            }
        }
        "github_project_settings" => add_code(&mut responses, "404", "github_project_not_found"),
        "save_github_project_connection" | "delete_github_project_connection" => {
            add_code(&mut responses, "403", "github_manager_required");
            add_code(&mut responses, "404", "github_project_not_found");
            add_code(&mut responses, "422", "github_repository_not_installed");
            add_code(&mut responses, "422", "invalid_github_connection");
            add_code(&mut responses, "409", "github_label_conflict");
        }
        "github_connection" | "delete_github_connection" => {
            add_code(&mut responses, "404", "github_workspace_not_found");
        }
        "list_github_project_pulls"
        | "get_github_pull"
        | "list_github_pull_files"
        | "get_github_pull_contents"
        | "list_github_pull_threads"
        | "list_github_pull_conversation"
        | "get_github_pull_merge_base"
        | "create_github_review_comment"
        | "update_github_review_comment"
        | "delete_github_review_comment"
        | "reply_github_review_thread"
        | "resolve_github_review_thread"
        | "unresolve_github_review_thread"
        | "submit_github_review"
        | "discard_github_review"
        | "merge_github_pull"
        | "delete_github_pull_branch"
        | "mark_github_file_viewed"
        | "unmark_github_file_viewed" => {
            add_code(&mut responses, "403", "github_forbidden");
            add_code(&mut responses, "404", "github_workspace_not_found");
            add_code(&mut responses, "404", "github_project_not_found");
            add_code(&mut responses, "404", "pull_not_found");
            add_code(&mut responses, "409", "github_not_connected");
            add_code(&mut responses, "409", "github_reconnect");
            add_code(&mut responses, "409", "github_app_missing");
            add_code(&mut responses, "409", "github_app_recreate");
            add_code(&mut responses, "422", "github_refused");
            add_code(&mut responses, "429", "github_rate_limited");
            add_code(&mut responses, "502", "github_unavailable");
            match operation_id {
                "create_github_review_comment"
                | "reply_github_review_thread"
                | "update_github_review_comment" => {
                    add_code(&mut responses, "422", "invalid_review_comment");
                    if operation_id == "create_github_review_comment" {
                        add_code(&mut responses, "409", "pull_head_changed");
                    }
                }
                "submit_github_review" => {
                    add_code(&mut responses, "422", "invalid_review");
                    add_code(&mut responses, "422", "cannot_review_own_pull");
                    add_code(&mut responses, "422", "review_empty");
                }
                "discard_github_review" => add_code(&mut responses, "404", "no_pending_review"),
                "merge_github_pull" => {
                    add_code(&mut responses, "409", "pull_head_changed");
                    add_code(&mut responses, "422", "invalid_merge");
                    add_code(&mut responses, "422", "merge_blocked");
                }
                "delete_github_pull_branch" => {
                    add_code(&mut responses, "422", "branch_not_deletable")
                }
                _ => {}
            }
        }
        "finish_github_connection" => {
            add_code(&mut responses, "403", "github_connect_mismatch");
            add_code(&mut responses, "404", "github_workspace_not_found");
            add_code(&mut responses, "409", "github_account_taken");
            add_code(&mut responses, "422", "github_connect_failed");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "start_github_connection" => {
            add_code(&mut responses, "404", "github_workspace_not_found");
            add_code(&mut responses, "409", "github_app_missing");
            add_code(&mut responses, "409", "github_app_recreate");
            add_code(&mut responses, "422", "invalid_redirect");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "save_github_app_client" => {
            add_code(&mut responses, "403", "github_manager_required");
            add_code(&mut responses, "404", "github_workspace_not_found");
            add_code(&mut responses, "409", "github_client_not_needed");
            add_code(&mut responses, "422", "github_https_required");
            add_code(&mut responses, "422", "invalid_github_client");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "start_github_manifest" => {
            add_code(&mut responses, "403", "github_manager_required");
            add_code(&mut responses, "404", "github_workspace_not_found");
            add_code(&mut responses, "409", "github_app_exists");
            add_code(&mut responses, "422", "github_https_required");
            add_code(&mut responses, "422", "invalid_github_organization");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "github_manifest_callback" => {
            add_code(&mut responses, "400", "invalid_github_registration");
            add_code(&mut responses, "409", "github_app_exists");
            add_code(&mut responses, "502", "github_registration_failed");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "create_workspace" => {
            add_code(&mut responses, "409", "workspace_limit_reached");
            add_code(&mut responses, "422", "invalid_workspace_name");
        }
        "get_workspace" | "get_workspace_storage" => {
            add_code(&mut responses, "404", "workspace_resource_not_found");
        }
        "rename_workspace" => {
            workspace_resource_errors(&mut responses);
            add_code(&mut responses, "422", "invalid_workspace_name");
        }
        "list_members" | "get_member_profile" => {
            add_code(&mut responses, "404", "workspace_resource_not_found");
        }
        "put_member_note" => {
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "422", "invalid_note");
        }
        "change_member_role" | "remove_member" => {
            workspace_resource_errors(&mut responses);
            add_code(&mut responses, "409", "ownership_transfer_required");
        }
        "transfer_ownership" => {
            workspace_resource_errors(&mut responses);
            add_code(&mut responses, "409", "workspace_limit_reached");
            add_code(&mut responses, "409", "transfer_unavailable");
        }
        "restore_workspace" => {
            workspace_resource_errors(&mut responses);
            add_code(&mut responses, "409", "workspace_limit_reached");
        }
        "delete_workspace" | "delete_storage_file" => workspace_resource_errors(&mut responses),
        "create_invitation" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "409", "workspace_conflict");
            add_code(&mut responses, "409", "email_not_configured");
            add_code(&mut responses, "422", "invalid_email");
            add_code(&mut responses, "422", "invalid_guest_channels");
            add_code(&mut responses, "502", "email_failed");
        }
        "get_instance_settings" | "remove_smtp" | "get_job_limits" => {
            add_code(&mut responses, "403", "installation_admin_required");
        }
        "set_registration" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "email_not_configured");
        }
        "set_custom_page_policy" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "set_by_environment");
            add_code(&mut responses, "422", "invalid_frame_origin");
        }
        "set_oidc_provision" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "oidc_not_configured");
            add_code(&mut responses, "409", "set_by_environment");
        }
        "save_smtp" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "422", "invalid_smtp_settings");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "send_test_email" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "email_not_configured");
            add_code(&mut responses, "502", "email_failed");
        }
        "get_workspace_bucket" | "remove_workspace_bucket" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "workspace_resource_not_found");
        }
        "save_workspace_bucket" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "409", "storage_in_use");
            add_code(&mut responses, "422", "invalid_storage_settings");
            add_code(&mut responses, "502", "storage_unreachable");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "save_s3" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "storage_in_use");
            add_code(&mut responses, "422", "invalid_storage_settings");
            add_code(&mut responses, "502", "storage_unreachable");
            add_code(&mut responses, "503", "app_key_missing");
        }
        "remove_s3" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "storage_in_use");
            add_code(&mut responses, "502", "storage_unreachable");
        }
        "start_image_compression" => {
            add_code(&mut responses, "403", "installation_admin_required");
        }
        "save_limits" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "422", "invalid_limits");
        }
        "save_job_limits" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "422", "invalid_job_limits");
        }
        "save_storage_options" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "409", "storage_not_configured");
            add_code(&mut responses, "409", "storage_shared");
        }
        "list_invitations" | "list_audit" | "list_api_tokens" | "create_api_token"
        | "revoke_api_token" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "workspace_resource_not_found");
        }
        "revoke_invitation" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "workspace_resource_not_found");
        }
        "set_account_suspension" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "404", "user_not_found");
            add_code(&mut responses, "409", "root_account");
        }
        "set_instance_admin" => {
            add_code(&mut responses, "403", "root_required");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "404", "user_not_found");
            add_code(&mut responses, "409", "root_account");
            add_code(&mut responses, "409", "account_suspended");
        }
        "create_recovery_link" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "404", "user_not_found");
            add_code(&mut responses, "409", "root_account");
            add_code(&mut responses, "409", "own_account");
            add_code(&mut responses, "409", "account_suspended");
        }
        "reset_two_factor" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "404", "user_not_found");
            add_code(&mut responses, "409", "root_account");
            add_code(&mut responses, "409", "own_account");
        }
        "change_user_email" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            add_code(&mut responses, "404", "user_not_found");
            add_code(&mut responses, "409", "root_account");
            add_code(&mut responses, "409", "account_deleted");
            add_code(&mut responses, "409", "email_taken");
            add_code(&mut responses, "422", "invalid_email");
            add_code(&mut responses, "422", "same_email");
        }
        "list_admin_users" | "get_admin_user_summary" | "get_update_status" => {
            add_code(&mut responses, "403", "installation_admin_required");
        }
        "list_global_audit" | "export_global_audit" => {
            add_code(&mut responses, "403", "installation_admin_required");
        }
        "create_backup" | "list_backups" => {
            add_code(&mut responses, "403", "installation_admin_required");
        }
        "download_backup" | "delete_backup" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "backup_not_found");
        }
        "list_backup_workspaces" | "list_backup_items" | "restore_backup_item" => {
            add_code(&mut responses, "403", "installation_admin_required");
            add_code(&mut responses, "404", "backup_not_found");
            add_code(&mut responses, "422", "backup_unreadable");
            add_code(&mut responses, "503", "backup_unavailable");
            if operation_id != "list_backup_workspaces" {
                add_code(&mut responses, "404", "workspace_not_found");
            }
            if operation_id == "restore_backup_item" {
                add_code(&mut responses, "402", "trial_limit_reached");
                add_code(&mut responses, "404", "item_not_found");
                add_code(&mut responses, "409", "project_missing");
                add_code(&mut responses, "409", "teamspace_missing");
                add_code(&mut responses, "409", "database_row_limit");
                add_code(&mut responses, "413", "storage_quota_exceeded");
            }
        }
        id if attachment_list_operation(id) => {
            add_code(&mut responses, "400", "invalid_cursor");
            add_code(&mut responses, "404", "attachment_not_found");
        }
        id if attachment_upload_operation(id) => {
            add_code(&mut responses, "400", "invalid_multipart");
            if id == "upload_comment_attachments" {
                add_code(&mut responses, "403", "task_action_forbidden");
            }
            add_code(&mut responses, "404", "attachment_not_found");
            add_code(&mut responses, "413", "upload_too_large");
            add_code(&mut responses, "413", "storage_quota_exceeded");
            add_code(&mut responses, "422", "validation_failed");
        }
        id if attachment_operation(id) => {
            if id == "delete_comment_attachment" {
                add_code(&mut responses, "403", "task_action_forbidden");
            }
            add_code(&mut responses, "404", "attachment_not_found");
        }
        id if view_operation(id) => view_errors(id, &mut responses),
        "upload_page_file" => {
            add_code(&mut responses, "400", "invalid_multipart");
            add_code(&mut responses, "404", "page_file_not_found");
            add_code(&mut responses, "413", "upload_too_large");
            add_code(&mut responses, "413", "storage_quota_exceeded");
            add_code(&mut responses, "422", "validation_failed");
        }
        "download_page_file" => add_code(&mut responses, "404", "page_file_not_found"),
        "create_workspace_export" | "list_workspace_exports" | "download_workspace_export" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "workspace_resource_not_found");
            if operation_id == "create_workspace_export" {
                add_code(&mut responses, "409", "export_in_progress");
            }
        }
        "export_page" => {
            add_code(&mut responses, "404", "page_not_found");
            add_code(&mut responses, "413", "export_too_many_pages");
            add_code(&mut responses, "413", "export_too_large");
        }
        id if notion_import_operation(id) => notion_import_errors(id, &mut responses),
        id if asana_import_operation(id) => asana_import_errors(id, &mut responses),
        id if linear_import_operation(id) => linear_import_errors(id, &mut responses),
        id if trello_import_operation(id) => trello_import_errors(id, &mut responses),
        id if obsidian_import_operation(id) => obsidian_import_errors(id, &mut responses),
        "list_import_people" | "update_import_person" => {
            add_code(&mut responses, "403", "workspace_action_forbidden");
            add_code(&mut responses, "404", "import_person_not_found");
            if operation_id == "update_import_person" {
                add_code(&mut responses, "422", "validation_failed");
            }
        }
        id if orbit_import_operation(id) => orbit_import_errors(id, &mut responses),
        id if task_operation(id) => task_errors(id, &mut responses),
        id if page_comment_operation(id) => page_comment_errors(id, &mut responses),
        id if page_operation(id) => page_errors(id, &mut responses),
        id if database_operation(id) => database_errors(id, &mut responses),
        id if teamspace_operation(id) => teamspace_errors(id, &mut responses),
        "list_custom_pages" | "create_custom_page" | "update_custom_page" | "delete_custom_page" => {
            add_code(&mut responses, "404", "custom_page_not_found");
            if operation_id != "list_custom_pages" {
                add_code(&mut responses, "403", "workspace_action_forbidden");
            }
            if matches!(operation_id, "create_custom_page" | "update_custom_page") {
                add_code(&mut responses, "409", "custom_page_slug_taken");
                if operation_id == "create_custom_page" {
                    add_code(&mut responses, "409", "custom_page_limit");
                }
                add_code(&mut responses, "422", "validation_failed");
                add_code(&mut responses, "422", "custom_page_origin_not_allowed");
            }
            if matches!(operation_id, "update_custom_page" | "delete_custom_page") {
                add_code(&mut responses, "409", "conflict");
            }
        }
        id if id.contains("chat") => chat_errors(id, &mut responses),
        id if id.contains("send_route") || id == "set_mail_send_default" => {
            mail_send_route_errors(id, &mut responses);
        }
        id if id.contains("mail_domain") => mail_domain_errors(id, &mut responses),
        id if id.contains("mail_provider") => mail_provider_errors(id, &mut responses),
        id if id.contains("mailbox") || id.contains("mail_label") => {
            mailbox_errors(id, &mut responses);
        }
        id if mail_compose_operation(id) => mail_compose_errors(id, &mut responses),
        id if mail_draft_operation(id) => mail_draft_errors(id, &mut responses),
        id if mail_thread_operation(id) => mail_thread_errors(id, &mut responses),
        id if mail_content_operation(id) => mail_content_errors(id, &mut responses),
        _ => {}
    }
    if workspace_mail_operation(operation_id) {
        add_code(&mut responses, "403", "mail_disabled");
    }
    drive_errors(operation_id, false, &mut responses);
    // Orbit Cloud: these creates and restores are refused at the trial's limits.
    if matches!(
        operation_id,
        "create_task"
            | "restore_task"
            | "create_page"
            | "duplicate_page"
            | "restore_page"
            | "create_database_row"
            | "submit_database_form"
            | "create_invitation"
    ) {
        add_code(&mut responses, "402", "trial_limit_reached");
    }

    responses
        .into_iter()
        .map(|(status, codes)| (status, codes.join(", ")))
        .collect()
}

/// The problem codes of the Drive routes (`crate::drive`), for the session routes and the public API alike.
/// Operation ids that are not Drive operations are left alone.
fn drive_errors(
    operation_id: &str,
    public: bool,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    let id = operation_id.strip_prefix("public_").unwrap_or(operation_id);
    let reads = matches!(
        id,
        "list_drives"
            | "get_personal_drive"
            | "list_drive_members"
            | "list_drive_items"
            | "get_drive_item"
            | "list_drive_trash"
            | "search_drive"
            | "list_drive_recent"
            | "list_drive_starred"
            | "get_drive_item_access"
            | "list_drive_shared_with_me"
            | "list_drive_admin_drives"
            | "list_drive_orphans"
            | "download_drive_item"
            | "download_drive_zip"
            | "get_drive_upload"
            | "drive_upload_options"
    );
    let writes = matches!(
        id,
        "create_drive"
            | "update_drive"
            | "admin_update_drive"
            | "trash_drive"
            | "set_drive_member"
            | "admin_set_drive_member"
            | "remove_drive_member"
            | "admin_remove_drive_member"
            | "create_drive_folder"
            | "save_to_drive"
            | "rename_drive_item"
            | "move_drive_items"
            | "copy_drive_item"
            | "star_drive_item"
            | "unstar_drive_item"
            | "view_drive_item"
            | "trash_drive_items"
            | "restore_drive_item"
            | "delete_drive_item"
            | "empty_drive_trash"
            | "set_drive_share"
            | "remove_drive_share"
            | "transfer_drive_orphan"
            | "delete_drive_orphan"
            | "create_drive_upload"
            | "append_drive_upload"
            | "delete_drive_upload"
    );
    if !reads && !writes {
        return;
    }
    if id != "drive_upload_options" {
        add_code(responses, "403", "drive_forbidden");
        add_code(responses, "404", "drive_not_found");
    }
    if public {
        add_code(responses, "401", "unauthorized");
        if writes || id == "get_drive_upload" {
            // Every tus request, even a HEAD, needs `drive:write`.
            add_code(responses, "402", "workspace_read_only");
            add_code(responses, "503", "service_unavailable");
        }
    }
    // The request carries a body or a query that can be refused.
    if matches!(
        id,
        "create_drive"
            | "update_drive"
            | "admin_update_drive"
            | "trash_drive"
            | "set_drive_member"
            | "admin_set_drive_member"
            | "list_drive_items"
            | "create_drive_folder"
            | "save_to_drive"
            | "rename_drive_item"
            | "move_drive_items"
            | "copy_drive_item"
            | "trash_drive_items"
            | "search_drive"
            | "list_drive_recent"
            | "list_drive_starred"
            | "list_drive_shared_with_me"
            | "set_drive_share"
            | "transfer_drive_orphan"
            | "download_drive_item"
    ) {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
    if matches!(
        id,
        "update_drive" | "admin_update_drive" | "trash_drive" | "rename_drive_item"
    ) {
        add_code(responses, "409", "conflict");
    }
    if matches!(
        id,
        "create_drive"
            | "update_drive"
            | "admin_update_drive"
            | "rename_drive_item"
            | "move_drive_items"
            | "transfer_drive_orphan"
    ) {
        add_code(responses, "409", "name_taken");
    }
    if matches!(
        id,
        "create_drive" | "update_drive" | "admin_update_drive" | "set_drive_member"
    ) {
        add_code(responses, "409", "project_has_drive");
    }
    if matches!(
        id,
        "set_drive_member"
            | "admin_set_drive_member"
            | "remove_drive_member"
            | "admin_remove_drive_member"
    ) {
        add_code(responses, "409", "last_manager");
    }
    match id {
        "move_drive_items" => {
            add_code(responses, "422", "move_into_descendant");
            add_code(responses, "422", "too_deep");
            add_code(responses, "422", "too_many_items");
        }
        "copy_drive_item" => {
            add_code(responses, "409", "item_not_ready");
            add_code(responses, "413", "storage_quota_exceeded");
            add_code(responses, "422", "copy_too_large");
            add_code(responses, "422", "move_into_descendant");
            add_code(responses, "422", "too_deep");
            add_code(responses, "422", "too_many_items");
        }
        "create_drive_folder" | "transfer_drive_orphan" => add_code(responses, "422", "too_deep"),
        "save_to_drive" => {
            add_code(responses, "413", "storage_quota_exceeded");
            add_code(responses, "413", "drive_file_too_large");
            add_code(responses, "422", "too_deep");
        }
        "trash_drive_items" => add_code(responses, "422", "too_many_items"),
        "restore_drive_item" => {
            add_code(responses, "409", "name_taken");
            add_code(responses, "422", "not_trashed");
            add_code(responses, "422", "parent_unavailable");
        }
        "delete_drive_item" => add_code(responses, "422", "not_trashed"),
        "set_drive_share" => {
            add_code(responses, "422", "item_trashed");
            add_code(responses, "422", "share_guest");
            add_code(responses, "422", "share_with_self");
        }
        "download_drive_item" => {
            add_code(responses, "409", "item_not_ready");
            add_code(responses, "422", "item_is_folder");
        }
        "download_drive_zip" => {
            add_code(responses, "413", "zip_too_large");
            add_code(responses, "422", "item_not_folder");
            add_code(responses, "503", "zip_busy");
        }
        "create_drive_upload" => {
            add_code(responses, "400", "invalid_header");
            add_code(responses, "400", "invalid_upload_metadata");
            add_code(responses, "400", "upload_length_required");
            add_code(responses, "400", "upload_defer_length_unsupported");
            add_code(responses, "413", "upload_length_exceeded");
            add_code(responses, "413", "drive_file_too_large");
            add_code(responses, "422", "validation_failed");
            add_code(responses, "422", "too_deep");
            add_code(responses, "413", "storage_quota_exceeded");
        }
        "append_drive_upload" => {
            add_code(responses, "400", "invalid_header");
            add_code(responses, "400", "upload_offset_required");
            add_code(responses, "400", "upload_body_incomplete");
            add_code(responses, "400", "part_too_small");
            add_code(responses, "400", "too_many_parts");
            add_code(responses, "409", "upload_offset_mismatch");
            add_code(responses, "409", "upload_busy");
            add_code(responses, "409", "upload_complete");
            add_code(responses, "413", "upload_length_exceeded");
            add_code(responses, "415", "unsupported_media_type");
            add_code(responses, "423", "upload_locked");
            add_code(responses, "413", "storage_quota_exceeded");
        }
        "delete_drive_upload" => add_code(responses, "423", "upload_locked"),
        _ => {}
    }
}

fn add_code(
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
    status: &'static str,
    code: &'static str,
) {
    let codes = responses.entry(status).or_default();
    if !codes.contains(&code) {
        codes.push(code);
    }
}

fn unsafe_operation(operation_id: &str) -> bool {
    !(operation_id.starts_with("list_")
        || operation_id.starts_with("get_")
        || operation_id.starts_with("download_")
        || matches!(
            operation_id,
            "me" | "setup_status"
                | "export_global_audit"
                | "search_pages"
                | "provider_callback"
                | "search_drive"
                | "drive_upload_options"
        ))
}

fn invalid_request_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_discord_event"
            | "billing_checkout"
            | "setup_complete"
            | "login"
            | "update_me"
            | "put_status"
            | "create_push_subscription"
            | "create_apns_device"
            | "create_fcm_device"
            | "put_notification_preferences"
            | "put_shortcuts"
            | "change_password"
            | "recovery_request"
            | "recovery_complete"
            | "registration_request"
            | "registration_complete"
            | "set_registration"
            | "set_oidc_provision"
            | "set_custom_page_policy"
            | "save_smtp"
            | "save_s3"
            | "save_sign_in_provider"
            | "start_provider_sign_in"
            | "exchange_provider_sign_in"
            | "link_provider_sign_in"
            | "save_workspace_bucket"
            | "save_storage_options"
            | "save_limits"
            | "save_job_limits"
            | "list_backup_items"
            | "restore_backup_item"
            | "create_workspace"
            | "rename_workspace"
            | "list_members"
            | "get_member_profile"
            | "put_member_note"
            | "change_member_role"
            | "remove_member"
            | "transfer_ownership"
            | "create_invitation"
            | "list_invitations"
            | "accept_invitation"
            | "preview_invitation"
            | "delete_workspace"
            | "restore_workspace"
            | "list_audit"
            | "list_api_tokens"
            | "create_api_token"
            | "revoke_api_token"
            | "set_account_suspension"
            | "set_instance_admin"
            | "list_global_audit"
            | "export_global_audit"
            | "list_projects"
            | "create_project"
            | "update_project"
            | "delete_project"
            | "list_project_members"
            | "add_project_member"
            | "remove_project_member"
            | "restore_project"
            | "list_project_trash"
            | "list_statuses"
            | "create_status"
            | "update_status"
            | "delete_status"
            | "reorder_statuses"
            | "list_labels"
            | "list_project_labels"
            | "create_label"
            | "update_label"
            | "delete_label"
            | "create_milestone"
            | "update_milestone"
            | "delete_milestone"
            | "reorder_milestones"
            | "create_cycle"
            | "update_cycle"
            | "delete_cycle"
            | "list_tasks"
            | "query_tasks"
            | "create_task"
            | "update_task"
            | "create_task_relation"
            | "bulk_tasks"
            | "reorder_tasks"
            | "delete_task"
            | "restore_task"
            | "list_task_trash"
            | "get_trashed_task"
            | "purge_task"
            | "get_trashed_project"
            | "list_trashed_project_tasks"
            | "list_comments"
            | "create_comment"
            | "update_comment"
            | "delete_comment"
            | "list_task_attachments"
            | "list_comment_attachments"
            | "create_view"
            | "update_view"
            | "reorder_view_favorites"
            | "put_view_preference"
            | "put_project_order"
            | "create_page"
            | "update_page"
            | "move_page"
            | "delete_page"
            | "restore_page"
            | "purge_page"
            | "duplicate_page"
            | "export_page"
            | "search_pages"
            | "move_page_favorite"
            | "list_page_versions"
            | "restore_page_version"
            | "set_page_lock"
            | "list_recent_pages"
            | "create_teamspace"
            | "update_teamspace"
            | "delete_teamspace"
            | "move_teamspace"
            | "create_notion_import"
            | "get_notion_import"
            | "start_notion_import"
            | "create_asana_import"
            | "get_asana_import"
            | "start_asana_import"
            | "create_linear_import"
            | "get_linear_import"
            | "start_linear_import"
            | "create_trello_import"
            | "get_trello_import"
            | "start_trello_import"
            | "get_obsidian_import"
            | "start_obsidian_import"
            | "update_import_person"
            | "create_orbit_import"
            | "get_orbit_import"
            | "start_orbit_import"
            | "create_webhook"
            | "update_webhook"
    )
}

fn notion_import_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_notion_import"
            | "list_notion_imports"
            | "get_notion_import"
            | "start_notion_import"
            | "cancel_notion_import"
    )
}

fn notion_import_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "notion_import_not_found");
    match operation_id {
        "create_notion_import" => {
            add_code(responses, "409", "app_key_missing");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "422", "notion_token_invalid");
            add_code(responses, "502", "notion_unavailable");
        }
        "start_notion_import" => {
            add_code(responses, "404", "page_not_found");
            add_code(responses, "404", "teamspace_not_found");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "409", "notion_import_state_conflict");
            add_code(responses, "422", "validation_failed");
            add_code(responses, "422", "notion_import_too_large");
        }
        "cancel_notion_import" => add_code(responses, "409", "notion_import_state_conflict"),
        _ => {}
    }
}

fn asana_import_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_asana_import"
            | "list_asana_imports"
            | "get_asana_import"
            | "start_asana_import"
            | "cancel_asana_import"
    )
}

fn asana_import_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "asana_import_not_found");
    match operation_id {
        "create_asana_import" => {
            add_code(responses, "409", "app_key_missing");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "422", "asana_token_invalid");
            add_code(responses, "502", "asana_unavailable");
        }
        "start_asana_import" => {
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "409", "asana_import_state_conflict");
            add_code(responses, "422", "validation_failed");
        }
        "cancel_asana_import" => add_code(responses, "409", "asana_import_state_conflict"),
        _ => {}
    }
}

fn linear_import_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_linear_import"
            | "list_linear_imports"
            | "get_linear_import"
            | "start_linear_import"
            | "cancel_linear_import"
    )
}

fn linear_import_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "linear_import_not_found");
    match operation_id {
        "create_linear_import" => {
            add_code(responses, "409", "app_key_missing");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "422", "linear_token_invalid");
            add_code(responses, "502", "linear_unavailable");
        }
        "start_linear_import" => {
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "409", "linear_import_state_conflict");
            add_code(responses, "422", "validation_failed");
        }
        "cancel_linear_import" => add_code(responses, "409", "linear_import_state_conflict"),
        _ => {}
    }
}

fn obsidian_import_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_obsidian_import"
            | "list_obsidian_imports"
            | "get_obsidian_import"
            | "start_obsidian_import"
            | "cancel_obsidian_import"
    )
}

fn obsidian_import_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "obsidian_import_not_found");
    match operation_id {
        "create_obsidian_import" => {
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "413", "obsidian_archive_too_large");
            add_code(responses, "422", "obsidian_archive_invalid");
        }
        "start_obsidian_import" => {
            add_code(responses, "404", "page_not_found");
            add_code(responses, "404", "teamspace_not_found");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "409", "obsidian_import_state_conflict");
            add_code(responses, "422", "validation_failed");
            add_code(responses, "422", "obsidian_import_too_large");
        }
        "cancel_obsidian_import" => add_code(responses, "409", "obsidian_import_state_conflict"),
        _ => {}
    }
}

fn orbit_import_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_orbit_import"
            | "upload_orbit_import"
            | "list_orbit_imports"
            | "get_orbit_import"
            | "start_orbit_import"
            | "cancel_orbit_import"
    )
}

fn orbit_import_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "orbit_import_not_found");
    match operation_id {
        "create_orbit_import" => {
            add_code(responses, "403", "forbidden");
            add_code(responses, "409", "app_key_missing");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "422", "orbit_url_invalid");
            add_code(responses, "422", "orbit_token_invalid");
            add_code(responses, "422", "orbit_scope_missing");
            add_code(responses, "502", "orbit_unreachable");
        }
        "upload_orbit_import" => {
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "413", "orbit_export_too_large");
            add_code(responses, "422", "orbit_format_unsupported");
        }
        "start_orbit_import" => {
            add_code(responses, "403", "forbidden");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "409", "orbit_import_state_conflict");
            add_code(responses, "422", "validation_failed");
        }
        "cancel_orbit_import" => add_code(responses, "409", "orbit_import_state_conflict"),
        _ => {}
    }
}

fn trello_import_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_trello_import"
            | "list_trello_imports"
            | "get_trello_import"
            | "start_trello_import"
            | "cancel_trello_import"
    )
}

fn trello_import_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "trello_import_not_found");
    match operation_id {
        "create_trello_import" => {
            add_code(responses, "409", "app_key_missing");
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "422", "trello_key_invalid");
            add_code(responses, "422", "trello_token_invalid");
            add_code(responses, "502", "trello_unavailable");
        }
        "start_trello_import" => {
            add_code(responses, "409", "import_in_progress");
            add_code(responses, "409", "trello_import_state_conflict");
            add_code(responses, "422", "validation_failed");
        }
        "cancel_trello_import" => add_code(responses, "409", "trello_import_state_conflict"),
        _ => {}
    }
}

fn workspace_resource_errors(responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "403", "workspace_action_forbidden");
    add_code(responses, "404", "workspace_resource_not_found");
    add_code(responses, "409", "workspace_conflict");
    add_code(responses, "409", "conflict");
}

fn attachment_list_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_task_attachments" | "list_comment_attachments"
    )
}

fn attachment_upload_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "upload_task_attachments" | "upload_comment_attachments" | "create_attachment_comment"
    )
}

fn attachment_operation(operation_id: &str) -> bool {
    operation_id.contains("attachment")
}

fn task_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_projects"
            | "create_project"
            | "update_project"
            | "delete_project"
            | "list_project_members"
            | "add_project_member"
            | "remove_project_member"
            | "restore_project"
            | "list_project_trash"
            | "purge_project"
            | "empty_task_trash"
            | "get_trashed_project"
            | "list_trashed_project_tasks"
            | "get_trashed_task"
            | "purge_task"
            | "list_statuses"
            | "create_status"
            | "update_status"
            | "delete_status"
            | "reorder_statuses"
            | "list_labels"
            | "list_project_labels"
            | "create_label"
            | "update_label"
            | "delete_label"
            | "list_milestones"
            | "create_milestone"
            | "update_milestone"
            | "delete_milestone"
            | "reorder_milestones"
            | "list_cycles"
            | "create_cycle"
            | "update_cycle"
            | "delete_cycle"
            | "move_unfinished_cycle_tasks"
            | "list_tasks"
            | "query_tasks"
            | "get_task"
            | "list_task_relations"
            | "create_task_relation"
            | "delete_task_relation"
            | "create_task"
            | "update_task"
            | "bulk_tasks"
            | "reorder_tasks"
            | "delete_task"
            | "restore_task"
            | "list_task_trash"
            | "list_comments"
            | "create_comment"
            | "update_comment"
            | "delete_comment"
            | "list_time_entries"
            | "create_time_entry"
            | "update_time_entry"
            | "delete_time_entry"
    )
}

fn task_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "task_resource_not_found");
    if matches!(
        operation_id,
        "list_projects"
            | "list_project_trash"
            | "list_statuses"
            | "list_labels"
            | "list_project_labels"
            | "list_tasks"
            | "query_tasks"
            | "list_task_trash"
            | "list_trashed_project_tasks"
            | "list_comments"
    ) {
        add_code(responses, "400", "invalid_cursor");
    }
    if matches!(
        operation_id,
        "create_project"
            | "update_project"
            | "create_status"
            | "update_status"
            | "delete_status"
            | "reorder_statuses"
            | "create_label"
            | "update_label"
            | "create_milestone"
            | "update_milestone"
            | "reorder_milestones"
            | "create_cycle"
            | "update_cycle"
            | "create_task"
            | "update_task"
            | "bulk_tasks"
            | "reorder_tasks"
            | "create_comment"
            | "update_comment"
            | "create_task_relation"
            | "delete_task_relation"
            | "create_time_entry"
            | "update_time_entry"
    ) || operation_id == "list_tasks"
    {
        add_code(responses, "422", "validation_failed");
    }
    if operation_id == "query_tasks" {
        add_code(responses, "422", "invalid_filter");
    }
    if matches!(operation_id, "create_task" | "update_task" | "bulk_tasks") {
        add_code(responses, "422", "parent_cycle");
        add_code(responses, "422", "parent_invalid");
    }
    if matches!(operation_id, "create_cycle" | "update_cycle") {
        add_code(responses, "409", "cycle_overlap");
    }
    if operation_id == "move_unfinished_cycle_tasks" {
        add_code(responses, "409", "no_next_cycle");
    }
    if matches!(
        operation_id,
        "create_project"
            | "create_status"
            | "create_label"
            | "create_milestone"
            | "create_task"
            | "create_comment"
            | "create_task_relation"
    ) {
        add_code(responses, "409", "task_conflict");
    }
    if matches!(
        operation_id,
        "update_project"
            | "delete_project"
            | "update_status"
            | "delete_status"
            | "reorder_statuses"
            | "update_label"
            | "delete_label"
            | "update_milestone"
            | "delete_milestone"
            | "reorder_milestones"
            | "update_cycle"
            | "delete_cycle"
            | "update_task"
            | "bulk_tasks"
            | "reorder_tasks"
            | "delete_task"
            | "update_comment"
            | "delete_comment"
            | "update_time_entry"
    ) {
        add_code(responses, "409", "task_conflict");
        add_code(responses, "409", "conflict");
    }
    if matches!(operation_id, "restore_project" | "restore_task") {
        add_code(responses, "409", "task_conflict");
        add_code(responses, "409", "conflict");
        add_code(responses, "409", "restore_conflict");
    }
    if matches!(operation_id, "update_task" | "bulk_tasks") {
        add_code(responses, "409", "github_content_read_only");
        add_code(responses, "409", "github_linked_move");
    }
    if matches!(
        operation_id,
        "update_comment"
            | "delete_comment"
            | "create_time_entry"
            | "update_time_entry"
            | "delete_time_entry"
    ) {
        add_code(responses, "403", "task_action_forbidden");
    }
    if matches!(
        operation_id,
        "purge_project" | "empty_task_trash" | "purge_task"
    ) {
        add_code(responses, "403", "task_action_forbidden");
    }
    if operation_id == "purge_task" {
        add_code(responses, "409", "task_not_trashed");
    }
    if operation_id == "purge_project" {
        add_code(responses, "409", "project_not_trashed");
    }
}

fn view_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_views"
            | "create_view"
            | "get_view"
            | "update_view"
            | "delete_view"
            | "favorite_view"
            | "unfavorite_view"
            | "reorder_view_favorites"
            | "get_view_preference"
            | "put_view_preference"
            | "get_project_order"
            | "put_project_order"
    )
}

fn view_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "task_resource_not_found");
    if matches!(
        operation_id,
        "create_view"
            | "update_view"
            | "reorder_view_favorites"
            | "get_view_preference"
            | "put_view_preference"
            | "put_project_order"
    ) {
        add_code(responses, "422", "validation_failed");
    }
    if matches!(
        operation_id,
        "create_view" | "update_view" | "put_view_preference"
    ) {
        add_code(responses, "422", "invalid_filter");
    }
    if matches!(operation_id, "update_view" | "delete_view") {
        add_code(responses, "403", "task_action_forbidden");
    }
    if operation_id == "update_view" {
        add_code(responses, "409", "conflict");
    }
}

fn page_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_pages"
            | "create_page"
            | "get_page"
            | "list_page_descendants"
            | "update_page"
            | "move_page"
            | "delete_page"
            | "restore_page"
            | "list_page_trash"
            | "get_trashed_page"
            | "purge_page"
            | "empty_page_trash"
            | "duplicate_page"
            | "search_pages"
            | "list_page_favorites"
            | "add_page_favorite"
            | "remove_page_favorite"
            | "move_page_favorite"
            | "list_page_versions"
            | "get_page_version"
            | "restore_page_version"
            | "set_page_lock"
            | "record_page_visit"
            | "list_recent_pages"
    )
}

fn page_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "page_not_found");
    if matches!(operation_id, "create_page" | "move_page") {
        add_code(responses, "404", "teamspace_not_found");
    }
    if matches!(
        operation_id,
        "create_page" | "update_page" | "move_page" | "search_pages" | "move_page_favorite"
    ) {
        add_code(responses, "422", "validation_failed");
    }
    if matches!(
        operation_id,
        "update_page" | "move_page" | "delete_page" | "restore_page" | "purge_page"
    ) {
        add_code(responses, "409", "conflict");
    }
    if matches!(operation_id, "purge_page" | "move_page") {
        add_code(responses, "403", "workspace_action_forbidden");
    }
    if operation_id == "purge_page" {
        add_code(responses, "409", "page_not_trashed");
    }
    if operation_id == "list_page_versions" {
        add_code(responses, "400", "invalid_cursor");
        add_code(responses, "422", "validation_failed");
    }
    if matches!(operation_id, "get_page_version" | "restore_page_version") {
        add_code(responses, "404", "page_version_not_found");
    }
    if operation_id == "restore_page_version" {
        add_code(responses, "409", "conflict");
    }
    if matches!(operation_id, "update_page" | "restore_page_version") {
        add_code(responses, "423", "page_locked");
    }
    if matches!(operation_id, "create_page" | "move_page") {
        add_code(responses, "409", "database_in_database");
    }
    if operation_id == "restore_page" {
        add_code(responses, "409", "database_trashed");
    }
    if matches!(
        operation_id,
        "restore_page" | "duplicate_page" | "create_page" | "move_page"
    ) {
        add_code(responses, "409", "database_row_limit");
    }
    if operation_id == "list_recent_pages" {
        add_code(responses, "422", "validation_failed");
    }
}

fn database_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "get_database"
            | "create_database_property"
            | "update_database_property"
            | "delete_database_property"
            | "create_database_view"
            | "update_database_view"
            | "delete_database_view"
            | "create_database_row"
            | "update_database_row_values"
            | "trash_database_rows"
            | "move_database_row"
            | "import_database_csv"
            | "create_database_from_csv"
            | "submit_database_form"
            | "create_database_template"
            | "update_database_template"
            | "delete_database_template"
    )
}

fn database_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "page_not_found");
    if operation_id == "get_database" {
        return;
    }
    add_code(responses, "400", "invalid_request");
    add_code(responses, "402", "workspace_read_only");
    add_code(responses, "422", "validation_failed");
    if operation_id.contains("property") || operation_id.contains("view") {
        add_code(responses, "423", "page_locked");
    }
    if matches!(
        operation_id,
        "update_database_property" | "delete_database_property"
    ) {
        add_code(responses, "404", "database_property_not_found");
        add_code(responses, "409", "database_title_property");
    }
    if matches!(
        operation_id,
        "update_database_view" | "delete_database_view"
    ) {
        add_code(responses, "404", "database_view_not_found");
    }
    match operation_id {
        "create_database_property" => add_code(responses, "409", "database_property_limit"),
        "create_database_view" => add_code(responses, "409", "database_view_limit"),
        "delete_database_view" => add_code(responses, "409", "database_last_view"),
        "create_database_row" => add_code(responses, "409", "database_row_limit"),
        "create_database_template" => add_code(responses, "409", "database_template_limit"),
        "update_database_template" | "delete_database_template" => {
            add_code(responses, "404", "database_template_not_found");
        }
        "import_database_csv" => {
            add_code(responses, "409", "database_row_limit");
            add_code(responses, "409", "database_property_limit");
            add_code(responses, "413", "request_too_large");
            add_code(responses, "423", "page_locked");
        }
        "create_database_from_csv" => add_code(responses, "413", "request_too_large"),
        "submit_database_form" => {
            add_code(responses, "404", "database_view_not_found");
            add_code(responses, "409", "database_form_closed");
            add_code(responses, "409", "database_row_limit");
            add_code(responses, "429", "database_form_rate_limited");
        }
        _ => {}
    }
}

fn page_comment_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_page_threads"
            | "create_page_thread"
            | "delete_page_thread"
            | "create_page_comment"
            | "update_page_comment"
            | "delete_page_comment"
            | "resolve_page_thread"
            | "reopen_page_thread"
    )
}

fn page_comment_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "page_not_found");
    if operation_id != "list_page_threads" && operation_id != "create_page_thread" {
        add_code(responses, "404", "page_comment_not_found");
    }
    if matches!(
        operation_id,
        "create_page_thread" | "create_page_comment" | "update_page_comment"
    ) {
        add_code(responses, "422", "validation_failed");
    }
    if matches!(
        operation_id,
        "delete_page_thread" | "update_page_comment" | "delete_page_comment"
    ) {
        add_code(responses, "403", "page_comment_forbidden");
    }
}

/// Every chat operation is in a workspace the caller may not be in, or names a conversation
/// or message the caller cannot see: both are `chat_not_found`.
fn chat_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "chat_not_found");
    if operation_id == "upload_chat_file" {
        add_code(responses, "400", "invalid_multipart");
        add_code(responses, "413", "upload_too_large");
        add_code(responses, "413", "storage_quota_exceeded");
        add_code(responses, "422", "validation_failed");
        return;
    }
    if matches!(
        operation_id,
        "download_chat_file" | "get_chat_emoji_image" | "get_chat_sticker_image"
    ) {
        return;
    }
    if operation_id == "create_chat_emoji" {
        add_code(responses, "400", "invalid_multipart");
        add_code(responses, "403", "chat_forbidden");
        add_code(responses, "409", "emoji_name_taken");
        add_code(responses, "409", "emoji_limit_reached");
        add_code(responses, "413", "emoji_too_large");
        add_code(responses, "413", "storage_quota_exceeded");
        add_code(responses, "422", "validation_failed");
        add_code(responses, "422", "invalid_emoji");
        return;
    }
    if operation_id == "create_chat_sticker" {
        add_code(responses, "400", "invalid_multipart");
        add_code(responses, "403", "chat_forbidden");
        add_code(responses, "409", "sticker_name_taken");
        add_code(responses, "409", "sticker_limit_reached");
        add_code(responses, "413", "sticker_too_large");
        add_code(responses, "413", "storage_quota_exceeded");
        add_code(responses, "422", "validation_failed");
        add_code(responses, "422", "invalid_sticker");
        return;
    }
    if matches!(operation_id, "delete_chat_emoji" | "delete_chat_sticker") {
        add_code(responses, "403", "chat_forbidden");
        return;
    }
    if operation_id == "click_chat_action" {
        add_code(responses, "403", "chat_forbidden");
        add_code(responses, "422", "validation_failed");
        add_code(responses, "409", "chat_conflict");
        add_code(responses, "502", "integration_failed");
        add_code(responses, "503", "app_key_missing");
        return;
    }
    if matches!(
        operation_id,
        "set_chat_webhook_interactivity"
            | "get_chat_webhook_signing_secret"
            | "rotate_chat_webhook_signing_secret"
            | "list_chat_webhook_deliveries"
    ) {
        add_code(responses, "403", "chat_forbidden");
        add_code(responses, "409", "chat_conflict");
        add_code(responses, "422", "validation_failed");
        add_code(responses, "503", "app_key_missing");
        return;
    }
    if operation_id.ends_with("_chat_webhook") || operation_id == "list_chat_webhooks" {
        add_code(responses, "403", "chat_forbidden");
        if matches!(operation_id, "create_chat_webhook" | "update_chat_webhook") {
            add_code(responses, "422", "validation_failed");
        }
        if operation_id == "create_chat_webhook" {
            add_code(responses, "409", "chat_conflict");
        }
        return;
    }
    if !operation_id.starts_with("list_") {
        add_code(responses, "422", "validation_failed");
    }
    if matches!(operation_id, "send_chat_message" | "edit_chat_message") {
        add_code(responses, "422", "chat_message_too_long");
    }
    if matches!(
        operation_id,
        "create_chat_channel" | "update_chat_channel" | "add_chat_reaction"
    ) {
        add_code(responses, "409", "chat_conflict");
    }
    if !(operation_id.starts_with("list_")
        || operation_id.starts_with("get_")
        || operation_id.starts_with("read_")
        || matches!(
            operation_id,
            "create_chat_channel" | "open_chat_dm" | "follow_chat_thread" | "restore_chat_read"
        ))
    {
        add_code(responses, "403", "chat_forbidden");
    }
}

/// Mail domain routes need `mail.manage`; an outsider of the workspace gets `mail_not_found`.
fn mail_domain_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    if matches!(
        operation_id,
        "create_mail_domain"
            | "set_mail_domain_catch_all"
            | "set_mail_domain_enabled"
            | "set_mail_domain_route"
            | "move_mail_domain"
    ) {
        add_code(responses, "400", "invalid_request");
    }
    if operation_id == "move_mail_domain" {
        add_code(responses, "403", "installation_admin_required");
        add_code(responses, "404", "mail_not_found");
        add_code(responses, "409", "domain_has_mailboxes");
        add_code(responses, "409", "domain_claimed");
        add_code(responses, "422", "validation_failed");
        return;
    }
    add_code(responses, "403", "mail_forbidden");
    add_code(responses, "404", "mail_not_found");
    match operation_id {
        "create_mail_domain" => {
            add_code(responses, "409", "domain_claimed");
            add_code(responses, "409", "domain_exists");
            add_code(responses, "422", "validation_failed");
        }
        "delete_mail_domain" => add_code(responses, "409", "domain_has_mailboxes"),
        "set_mail_domain_catch_all" | "set_mail_domain_route" => {
            add_code(responses, "422", "validation_failed");
        }
        _ => {}
    }
}

/// Send route routes: the root user's instance routes, or a workspace's (`mail.manage`).
fn mail_send_route_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    if operation_id.contains("instance") || operation_id == "set_mail_send_default" {
        add_code(responses, "403", "installation_admin_required");
    } else {
        add_code(responses, "403", "mail_forbidden");
        add_code(responses, "404", "mail_not_found");
    }
    if operation_id.starts_with("create_")
        || operation_id.starts_with("update_")
        || operation_id.starts_with("set_")
        || operation_id.starts_with("test_")
    {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
    if operation_id.starts_with("create_") || operation_id.starts_with("update_") {
        add_code(responses, "422", "hostname_required");
        add_code(responses, "422", "direct_not_available");
        add_code(responses, "422", "private_host_refused");
        add_code(responses, "422", "plain_smtp_refused");
    }
    if operation_id.starts_with("create_workspace_") {
        add_code(responses, "403", "workspace_providers_disabled");
    }
    if operation_id.starts_with("delete_") {
        add_code(responses, "409", "route_in_use");
        add_code(responses, "409", "route_is_default");
    }
    if operation_id.contains("instance") {
        add_code(responses, "404", "mail_not_found");
    }
}

/// Mail provider routes: the root user's instance providers, or a workspace's (`mail.manage`).
fn mail_provider_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    if operation_id.contains("instance") {
        add_code(responses, "403", "installation_admin_required");
    } else {
        add_code(responses, "403", "mail_forbidden");
    }
    add_code(responses, "404", "mail_not_found");
    if operation_id.starts_with("create_") || operation_id.starts_with("update_") {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
    if operation_id == "create_workspace_mail_provider" {
        add_code(responses, "403", "workspace_providers_disabled");
    }
    if operation_id.starts_with("delete_") {
        add_code(responses, "409", "provider_in_use");
    }
}

/// Mailbox and mail label routes: reads for members (outsiders get `mail_not_found`), changes
/// need `mail.manage`.
fn mailbox_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "mail_not_found");
    if matches!(
        operation_id,
        "list_mailboxes" | "get_mailbox" | "list_mail_labels"
    ) {
        return;
    }
    add_code(responses, "403", "mail_forbidden");
    if !operation_id.starts_with("delete_") && !operation_id.starts_with("remove_") {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
    match operation_id {
        "create_mailbox" => {
            add_code(responses, "409", "address_taken");
            add_code(responses, "409", "member_has_mailbox");
        }
        "add_mailbox_alias" => add_code(responses, "409", "address_taken"),
        "remove_mailbox_address" => add_code(responses, "409", "address_primary"),
        "add_mailbox_member" | "remove_mailbox_member" => {
            add_code(responses, "409", "mailbox_personal");
        }
        "set_mailbox_status" => add_code(responses, "409", "mailbox_owner_left"),
        "create_mail_label" | "update_mail_label" => {
            add_code(responses, "409", "label_exists");
        }
        _ => {}
    }
}

/// The workspace mail routes, refused with `mail_disabled` while Mail is off for the instance (not
/// the root user's routes, nor the content-token routes of the message frame).
fn workspace_mail_operation(operation_id: &str) -> bool {
    let instance_route = operation_id == "move_mail_domain" || operation_id.contains("instance");
    let token_route = matches!(
        operation_id,
        "get_mail_content" | "get_mail_part" | "get_mail_image"
    );
    let mail_route = operation_id.contains("mail_domain")
        || operation_id.contains("mail_provider")
        || operation_id.contains("send_route")
        || operation_id.contains("mailbox")
        || operation_id.contains("mail_label")
        || operation_id.contains("mail_receipt")
        || mail_thread_operation(operation_id)
        || mail_compose_operation(operation_id)
        || mail_draft_operation(operation_id)
        || mail_content_operation(operation_id);
    mail_route && !instance_route && !token_route
}

fn mail_compose_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_from_addresses"
            | "get_mail_signature"
            | "put_mail_signature"
            | "delete_mail_signature"
            | "list_mail_snippets"
            | "create_mail_snippet"
            | "update_mail_snippet"
            | "delete_mail_snippet"
            | "get_mail_settings"
            | "put_mail_settings"
    )
}

/// Compose routes are the caller's own: another member's id is `mail_not_found`.
fn mail_compose_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "mail_not_found");
    if matches!(
        operation_id,
        "list_from_addresses"
            | "put_mail_signature"
            | "create_mail_snippet"
            | "update_mail_snippet"
            | "put_mail_settings"
    ) {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
}

fn mail_draft_operation(operation_id: &str) -> bool {
    operation_id.ends_with("_mail_draft")
        || operation_id.ends_with("_mail_drafts")
        || operation_id.ends_with("_mail_draft_file")
}

/// Drafts are the caller's own: another member's id is `mail_not_found`.
fn mail_draft_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "mail_not_found");
    if matches!(
        operation_id,
        "list_mail_drafts" | "create_mail_draft" | "update_mail_draft" | "update_mail_draft_file"
    ) {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
    match operation_id {
        "create_mail_draft" => add_code(responses, "409", "draft_conflict"),
        "update_mail_draft" => add_code(responses, "409", "draft_conflict"),
        "upload_mail_draft_file" => {
            add_code(responses, "400", "invalid_multipart");
            add_code(responses, "413", "upload_too_large");
            add_code(responses, "413", "storage_quota_exceeded");
            add_code(responses, "422", "validation_failed");
            add_code(responses, "422", "draft_files_limit");
            add_code(responses, "422", "inline_not_image");
        }
        _ => {}
    }
}

fn mail_thread_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_mail_threads"
            | "get_mail_thread"
            | "update_mail_thread"
            | "update_mail_threads"
            | "get_mail_counts"
            | "search_mail"
            | "get_mail_me"
    )
}

/// Thread routes are for mailbox members; anyone else gets `mail_not_found`.
fn mail_thread_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "mail_not_found");
    if matches!(
        operation_id,
        "list_mail_threads" | "update_mail_thread" | "update_mail_threads" | "search_mail"
    ) {
        add_code(responses, "400", "invalid_request");
        add_code(responses, "422", "validation_failed");
    }
}

fn mail_content_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "create_mail_view_url"
            | "get_mail_content"
            | "get_mail_part"
            | "get_mail_image"
            | "download_mail_attachment"
            | "download_mail_message"
            | "set_mail_sender_pref"
    )
}

/// Content routes are for mailbox members; a bad, expired or foreign content token is
/// `mail_not_found` too.
fn mail_content_errors(
    operation_id: &str,
    responses: &mut BTreeMap<&'static str, Vec<&'static str>>,
) {
    add_code(responses, "404", "mail_not_found");
    match operation_id {
        "create_mail_view_url" | "set_mail_sender_pref" => {
            add_code(responses, "400", "invalid_request");
            add_code(responses, "422", "validation_failed");
        }
        "get_mail_image" => {
            add_code(responses, "400", "invalid_request");
            add_code(responses, "502", "mail_image_unavailable");
        }
        "download_mail_attachment" => add_code(responses, "400", "invalid_request"),
        _ => {}
    }
}

fn teamspace_operation(operation_id: &str) -> bool {
    matches!(
        operation_id,
        "list_teamspaces"
            | "create_teamspace"
            | "update_teamspace"
            | "delete_teamspace"
            | "move_teamspace"
    )
}

fn teamspace_errors(operation_id: &str, responses: &mut BTreeMap<&'static str, Vec<&'static str>>) {
    add_code(responses, "404", "teamspace_not_found");
    if matches!(
        operation_id,
        "create_teamspace" | "update_teamspace" | "move_teamspace"
    ) {
        add_code(responses, "422", "validation_failed");
    }
    if matches!(
        operation_id,
        "update_teamspace" | "delete_teamspace" | "move_teamspace"
    ) {
        add_code(responses, "409", "conflict");
    }
    if operation_id == "delete_teamspace" {
        add_code(responses, "403", "workspace_action_forbidden");
        add_code(responses, "409", "teamspace_not_empty");
        add_code(responses, "422", "last_teamspace");
    }
}

fn add_download_media_types(operation_id: &str, operation: &mut utoipa::openapi::path::Operation) {
    let schema = match operation_id {
        "download_task_attachment" | "download_comment_attachment" => "AttachmentDownload",
        "download_page_file" => "PageFileDownload",
        "download_chat_file" => "ChatFileDownload",
        _ => return,
    };
    let Some(RefOr::T(response)) = operation.responses.responses.get_mut("200") else {
        return;
    };
    for media_type in [
        "application/pdf",
        "image/avif",
        "image/gif",
        "image/jpeg",
        "image/png",
        "image/svg+xml",
        "image/webp",
        "text/html",
    ] {
        response.content.insert(
            media_type.to_owned(),
            Content::new(Some(Ref::from_schema_name(schema))),
        );
    }
}

fn problem_response(
    description: &str,
    schema: &str,
) -> utoipa::openapi::RefOr<utoipa::openapi::Response> {
    ResponseBuilder::new()
        .description(description)
        .content(
            "application/problem+json",
            Content::new(Some(Ref::from_schema_name(schema))),
        )
        .build()
        .into()
}

pub fn openapi_json() -> Result<String, serde_json::Error> {
    let mut json = serde_json::to_string_pretty(&ApiDocument::openapi())?;
    json.push('\n');
    Ok(json)
}
